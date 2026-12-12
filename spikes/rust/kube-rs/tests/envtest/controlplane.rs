//! A hand-rolled envtest: etcd + kube-apiserver from the binaries
//! `make envtest-assets` already downloads, the SHIPPED CRD applied, and an
//! admin client. controller-runtime's `envtest.Environment` does all of this in
//! Go; kube-rs has no equivalent, so this file is the cost of not having one.

use std::fs;
use std::net::TcpListener;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

use anyhow::{Context, bail};
use k8s_openapi::apiextensions_apiserver::pkg::apis::apiextensions::v1::CustomResourceDefinition;
use kube::api::{Api, PostParams};
use kube::config::{KubeConfigOptions, Kubeconfig};
use kube::runtime::wait::{await_condition, conditions};
use kube::{Client, Config};

const ADMIN_TOKEN: &str = "spike-envtest-admin";

pub struct ControlPlane {
    children: Vec<Child>,
    dir: PathBuf,
    pub config: Config,
}

impl Drop for ControlPlane {
    fn drop(&mut self) {
        // apiserver first, then etcd. Drop runs on panic too, so a failing
        // case never leaves a control plane behind.
        for child in self.children.iter_mut().rev() {
            let _ = child.kill();
            let _ = child.wait();
        }
        let _ = fs::remove_dir_all(&self.dir);
    }
}

fn free_port() -> anyhow::Result<u16> {
    Ok(TcpListener::bind("127.0.0.1:0")?.local_addr()?.port())
}

fn spawn(bin: &Path, args: &[String], log: &Path) -> anyhow::Result<Child> {
    let out = fs::File::create(log)?;
    Command::new(bin)
        .args(args)
        .stdout(Stdio::from(out.try_clone()?))
        .stderr(Stdio::from(out))
        .spawn()
        .with_context(|| format!("spawning {}", bin.display()))
}

impl ControlPlane {
    pub async fn start(assets: &Path, crd: &Path) -> anyhow::Result<Self> {
        let dir = std::env::temp_dir().join(format!("nfp-envtest-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(dir.join("certs"))?;

        // The apiserver refuses to start without a service-account signing key.
        let sa_key = dir.join("sa.key");
        let status = Command::new("openssl")
            .args(["genrsa", "-out"])
            .arg(&sa_key)
            .arg("2048")
            .stderr(Stdio::null())
            .status()
            .context("openssl genrsa (needed for the service-account signing key)")?;
        if !status.success() {
            bail!("openssl genrsa failed");
        }
        fs::write(
            dir.join("tokens.csv"),
            format!("{ADMIN_TOKEN},admin,admin,\"system:masters\"\n"),
        )?;

        let (etcd_port, peer_port, api_port) = (free_port()?, free_port()?, free_port()?);
        let mut cp = ControlPlane {
            children: Vec::new(),
            dir: dir.clone(),
            config: Config::new("https://127.0.0.1".parse()?),
        };

        let etcd_url = format!("http://127.0.0.1:{etcd_port}");
        let peer_url = format!("http://127.0.0.1:{peer_port}");
        cp.children.push(spawn(
            &assets.join("etcd"),
            &[
                "--name=default".into(),
                format!("--data-dir={}", dir.join("etcd").display()),
                format!("--listen-client-urls={etcd_url}"),
                format!("--advertise-client-urls={etcd_url}"),
                format!("--listen-peer-urls={peer_url}"),
                format!("--initial-advertise-peer-urls={peer_url}"),
                format!("--initial-cluster=default={peer_url}"),
                "--unsafe-no-fsync=true".into(),
            ],
            &dir.join("etcd.log"),
        )?);

        cp.children.push(spawn(
            &assets.join("kube-apiserver"),
            &[
                format!("--etcd-servers={etcd_url}"),
                format!("--cert-dir={}", dir.join("certs").display()),
                format!("--secure-port={api_port}"),
                "--bind-address=127.0.0.1".into(),
                "--advertise-address=127.0.0.1".into(),
                "--service-cluster-ip-range=10.0.0.0/24".into(),
                "--allow-privileged=true".into(),
                "--authorization-mode=RBAC".into(),
                format!("--token-auth-file={}", dir.join("tokens.csv").display()),
                "--service-account-issuer=https://127.0.0.1".into(),
                format!("--service-account-key-file={}", sa_key.display()),
                format!("--service-account-signing-key-file={}", sa_key.display()),
                "--disable-admission-plugins=ServiceAccount".into(),
            ],
            &dir.join("kube-apiserver.log"),
        )?);

        // The apiserver self-signs its serving certificate into --cert-dir;
        // the client skips verification rather than racing to read it. A test
        // harness only — the shipped binary uses the in-cluster config.
        let kubeconfig = format!(
            "apiVersion: v1\nkind: Config\nclusters:\n- name: envtest\n  cluster:\n    server: https://127.0.0.1:{api_port}\n    insecure-skip-tls-verify: true\nusers:\n- name: admin\n  user:\n    token: {ADMIN_TOKEN}\ncontexts:\n- name: envtest\n  context:\n    cluster: envtest\n    user: admin\ncurrent-context: envtest\n"
        );
        let kubeconfig_path = dir.join("kubeconfig");
        fs::write(&kubeconfig_path, kubeconfig)?;
        cp.config = Config::from_custom_kubeconfig(
            Kubeconfig::read_from(&kubeconfig_path)?,
            &KubeConfigOptions::default(),
        )
        .await?;

        let client = cp.client()?;
        let deadline = Instant::now() + Duration::from_secs(60);
        loop {
            match client.apiserver_version().await {
                Ok(_) => break,
                Err(_) if Instant::now() < deadline => {
                    tokio::time::sleep(Duration::from_millis(200)).await
                }
                Err(e) => bail!(
                    "apiserver never became ready (logs in {}): {e}",
                    dir.display()
                ),
            }
        }

        // The SHIPPED CRD, not one derived from the Rust types: a field the
        // Rust types spell differently is pruned by the real schema and the
        // tests see it.
        let crd: CustomResourceDefinition = serde_yaml::from_str(&fs::read_to_string(crd)?)?;
        let name = crd.metadata.name.clone().unwrap_or_default();
        let crds: Api<CustomResourceDefinition> = Api::all(client.clone());
        crds.create(&PostParams::default(), &crd).await?;
        tokio::time::timeout(
            Duration::from_secs(30),
            await_condition(crds, &name, conditions::is_crd_established()),
        )
        .await
        .context("CRD never became Established")??;
        Ok(cp)
    }

    pub fn client(&self) -> anyhow::Result<Client> {
        Ok(Client::try_from(self.config.clone())?)
    }
}
