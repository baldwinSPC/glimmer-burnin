//! The envtest tier for the kube-rs NodeFingerprint reconciler.
//!
//! `harness = false`: libtest has no TestMain, so there is nowhere to start one
//! control plane for the whole suite and stop it afterwards. This main is that
//! TestMain. Filter cases with a substring argument:
//! `cargo test --test envtest -- drift`.
//!
//! Every case reconciles against a REAL apiserver + etcd with the SHIPPED CRD,
//! and every assertion reads the apiserver's copy — never the reconciler's.

mod controlplane;

use std::collections::BTreeMap;
use std::future::Future;
use std::panic::AssertUnwindSafe;
use std::path::PathBuf;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::task::{Context as TaskContext, Poll};
use std::time::Duration;

use anyhow::{Context, bail, ensure};
use futures::FutureExt;
use futures::future::BoxFuture;
use k8s_openapi::api::core::v1::{Namespace, Node};
use k8s_openapi::api::events::v1::Event as K8sEvent;
use k8s_openapi::jiff::{SignedDuration, Timestamp};
use kube::api::{Api, DeleteParams, ListParams, ObjectMeta, Patch, PatchParams, PostParams};
use kube::client::{Body, ClientBuilder};
use kube::{Client, ResourceExt};
use nodefingerprint_kube_rs::api::*;
use nodefingerprint_kube_rs::controller::{self, Clock, Ctx};
use nodefingerprint_kube_rs::fingerprint::{DIGEST_SCHEME_VERSION, fingerprint_name};
use tower::{Layer, Service, ServiceExt};

use controlplane::ControlPlane;

// ─── Fixtures ─────────────────────────────────────────────────────────────────

static UNIQ: AtomicU64 = AtomicU64::new(0);

fn uniq(prefix: &str) -> String {
    format!(
        "{prefix}-{}-{}",
        std::process::id(),
        UNIQ.fetch_add(1, Ordering::Relaxed)
    )
}

/// sparkLabels() from the Go test, with one change the real apiserver forced:
/// the Go fixture's `nvidia.com/gpu.product: "NVIDIA GB10"` is not a legal
/// label value (no spaces), so the fake client accepts a node no cluster can
/// hold. GFD publishes it dashed, which is what is used here.
fn spark_labels(hostname: &str) -> BTreeMap<String, String> {
    [
        ("kubernetes.io/hostname", hostname),
        ("kubernetes.io/arch", "arm64"),
        ("nvidia.com/gpu.product", "NVIDIA-GB10"),
        ("nvidia.com/gpu.count", "1"),
        ("nvidia.com/gpu.memory", "131072"),
        ("glimmer.ai/gpu-arch", "sm_121"),
        ("glimmer.ai/hw-class", "dgx-spark"),
    ]
    .into_iter()
    .map(|(k, v)| (k.to_string(), v.to_string()))
    .collect()
}

/// A fixed fake clock, like the Go harness's `nowVal`.
#[derive(Clone)]
struct FakeClock(Arc<Mutex<Timestamp>>);

impl FakeClock {
    fn new() -> Self {
        FakeClock(Arc::new(Mutex::new(
            Timestamp::from_second(1_750_000_000).unwrap(),
        )))
    }
    fn get(&self) -> Timestamp {
        *self.0.lock().unwrap()
    }
    fn advance(&self, by: SignedDuration) {
        let mut t = self.0.lock().unwrap();
        *t = t.checked_add(by).unwrap();
    }
    fn clock(&self) -> Clock {
        let me = self.clone();
        Arc::new(move || me.get())
    }
}

struct Harness {
    admin: Client,
    ns: String,
    node: String,
    clock: FakeClock,
    ctx: Arc<Ctx>,
}

impl Harness {
    /// A fresh namespace (never deleted: envtest runs no namespace controller)
    /// and a node with the spark labels and kubelet-reported system info.
    async fn new(cp: &ControlPlane) -> anyhow::Result<Self> {
        Self::with_client(cp, cp.client()?).await
    }

    async fn with_client(cp: &ControlPlane, reconciler_client: Client) -> anyhow::Result<Self> {
        let admin = cp.client()?;
        let ns = uniq("nfp");
        Api::<Namespace>::all(admin.clone())
            .create(
                &PostParams::default(),
                &Namespace {
                    metadata: named(&ns),
                    ..Default::default()
                },
            )
            .await?;
        let node = uniq("spark");
        create_node(&admin, &node, spark_labels(&node)).await?;
        let clock = FakeClock::new();
        let mut ctx = Ctx::new(reconciler_client, ns.clone());
        ctx.now = clock.clock();
        Ok(Harness {
            admin,
            ns,
            node,
            clock,
            ctx: Arc::new(ctx),
        })
    }

    async fn reconcile(&self) -> Result<(), controller::Error> {
        // The node as the controller's reflector would hand it over.
        let node = Api::<Node>::all(self.admin.clone()).get(&self.node).await?;
        controller::reconcile(Arc::new(node), self.ctx.clone())
            .await
            .map(|_| ())
    }

    fn fps(&self) -> Api<NodeFingerprint> {
        Api::namespaced(self.admin.clone(), &self.ns)
    }

    /// The APISERVER's copy of the fingerprint.
    async fn fingerprint(&self) -> anyhow::Result<NodeFingerprint> {
        Ok(self.fps().get(&fingerprint_name(&self.node)).await?)
    }

    async fn relabel(&self, labels: BTreeMap<String, String>) -> anyhow::Result<()> {
        let nodes = Api::<Node>::all(self.admin.clone());
        let mut n = nodes.get(&self.node).await?;
        n.metadata.labels = Some(labels);
        nodes
            .replace(&self.node, &PostParams::default(), &n)
            .await?;
        Ok(())
    }

    /// HardwareDrift events about this harness's fingerprint, as the apiserver
    /// holds them. The kube-rs Recorder folds repeats into an event SERIES, so
    /// "emitted twice" shows up as a series count, not a second object.
    async fn drift_events(&self) -> anyhow::Result<Vec<K8sEvent>> {
        let events: Api<K8sEvent> = Api::namespaced(self.admin.clone(), &self.ns);
        Ok(events
            .list(&ListParams::default())
            .await?
            .items
            .into_iter()
            .filter(|e| e.reason.as_deref() == Some(EVENT_REASON_HARDWARE_DRIFT))
            .collect())
    }
}

fn named(name: &str) -> ObjectMeta {
    ObjectMeta {
        name: Some(name.into()),
        ..Default::default()
    }
}

async fn create_node(
    admin: &Client,
    name: &str,
    labels: BTreeMap<String, String>,
) -> anyhow::Result<()> {
    let nodes = Api::<Node>::all(admin.clone());
    let mut meta = named(name);
    meta.labels = Some(labels);
    nodes
        .create(
            &PostParams::default(),
            &Node {
                metadata: meta,
                ..Default::default()
            },
        )
        .await?;
    // Kubelet-reported facts live in status, so write them the way a kubelet
    // would: through the status subresource.
    let status = serde_json::json!({ "status": { "nodeInfo": {
        "kernelVersion": "6.11.0-1014-nvidia", "osImage": "Ubuntu 24.04 LTS", "architecture": "arm64",
        "machineID": "m", "systemUUID": "s", "bootID": "b", "containerRuntimeVersion": "c",
        "kubeletVersion": "v1.36.2", "kubeProxyVersion": "", "operatingSystem": "linux"
    }}});
    nodes
        .patch_status(name, &PatchParams::default(), &Patch::Merge(&status))
        .await?;
    Ok(())
}

fn drifted(
    fp: &NodeFingerprint,
) -> Option<k8s_openapi::apimachinery::pkg::apis::meta::v1::Condition> {
    fp.status.as_ref()?.condition(CONDITION_DRIFTED).cloned()
}

// ─── Conflict injection ───────────────────────────────────────────────────────

/// The tower equivalent of the Go suite's `interceptor.NewClient` /
/// conflictOnce: the FIRST status PUT to a NodeFingerprint is held while a
/// competing writer bumps the object's resourceVersion, so the apiserver
/// answers it with a real 409.
#[derive(Clone)]
struct ConflictOnce {
    fired: Arc<AtomicBool>,
    compete: Arc<dyn Fn() -> BoxFuture<'static, ()> + Send + Sync>,
}

impl<S> Layer<S> for ConflictOnce
where
    S: Service<http::Request<Body>> + Send + 'static,
    S::Future: Send + 'static,
    S::Error: Into<tower::BoxError> + Send + Sync,
    S::Response: Send + 'static,
{
    type Service = ConflictOnceSvc<S>;
    fn layer(&self, inner: S) -> Self::Service {
        // kube's stack is a BoxService, which is not Clone; a Buffer makes it
        // shareable across the held request's await point.
        ConflictOnceSvc {
            inner: tower::buffer::Buffer::new(inner, 64),
            cfg: self.clone(),
        }
    }
}

struct ConflictOnceSvc<S: Service<http::Request<Body>>> {
    inner: tower::buffer::Buffer<http::Request<Body>, S::Future>,
    cfg: ConflictOnce,
}

impl<S> Service<http::Request<Body>> for ConflictOnceSvc<S>
where
    S: Service<http::Request<Body>> + Send + 'static,
    S::Future: Send + 'static,
    S::Error: Into<tower::BoxError> + Send + Sync,
    S::Response: Send + 'static,
{
    type Response = S::Response;
    type Error = tower::BoxError;
    type Future = Pin<Box<dyn Future<Output = Result<S::Response, tower::BoxError>> + Send>>;

    fn poll_ready(&mut self, _: &mut TaskContext<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, req: http::Request<Body>) -> Self::Future {
        let path = req.uri().path();
        let fire = req.method() == http::Method::PUT
            && path.contains("/nodefingerprints/")
            && path.ends_with("/status")
            && !self.cfg.fired.swap(true, Ordering::SeqCst);
        let inner = self.inner.clone();
        let compete = self.cfg.compete.clone();
        Box::pin(async move {
            if fire {
                compete().await;
            }
            inner.oneshot(req).await
        })
    }
}

// ─── Cases ────────────────────────────────────────────────────────────────────

/// TestNodeFingerprint_CapturesTheNodesIdentity, against a real apiserver.
async fn captures_the_nodes_identity(cp: &ControlPlane) -> anyhow::Result<()> {
    let h = Harness::new(cp).await?;
    h.reconcile().await?;
    let fp = h.fingerprint().await?;
    let s = fp.status.clone().context("no status was written")?;

    ensure!(
        fp.spec.node_name == h.node,
        "spec.nodeName = {}",
        fp.spec.node_name
    );
    ensure!(
        s.kernel == "6.11.0-1014-nvidia" && s.os_image == "Ubuntu 24.04 LTS",
        "kernel/os = {} / {}",
        s.kernel,
        s.os_image
    );
    ensure!(
        s.digest.starts_with(&format!("{DIGEST_SCHEME_VERSION}:")),
        "digest = {}",
        s.digest
    );
    ensure!(
        s.captured_at.as_ref().map(|t| t.0) == Some(h.clock.get()),
        "capturedAt = {:?}, want the fake clock",
        s.captured_at
    );
    ensure!(s.gpus.len() == 1, "gpus = {:?}", s.gpus);
    let g = &s.gpus[0];
    ensure!(
        g.vendor == "nvidia" && g.model == "NVIDIA-GB10" && g.arch == "sm_121",
        "gpu = {g:?}"
    );
    ensure!(
        g.memory_bytes == 131072 << 20,
        "memory = {}",
        g.memory_bytes
    );
    ensure!(
        s.labels.get("nvidia.com/gpu.count").map(String::as_str) == Some("1"),
        "labels = {:?}",
        s.labels
    );
    ensure!(
        !s.labels.contains_key("kubernetes.io/hostname"),
        "hostname captured as identity"
    );
    ensure!(
        fp.labels().get(LABEL_NODE) == Some(&h.node),
        "missing node label"
    );
    let c = drifted(&fp).context("no Drifted condition")?;
    ensure!(
        c.status == "False" && c.reason == REASON_BASELINE_CAPTURED,
        "condition = {c:?}"
    );
    ensure!(
        h.drift_events().await?.is_empty(),
        "first capture emitted drift events"
    );
    Ok(())
}

/// TestNodeFingerprint_DigestIsStableAndDoesNotChurnTheObject. On a real
/// apiserver the resourceVersion check is meaningful: a no-op reconcile that
/// wrote anything would move it. Also: status writes go through the
/// subresource, so metadata.generation never moves.
async fn digest_is_stable_and_does_not_churn_the_object(cp: &ControlPlane) -> anyhow::Result<()> {
    let h = Harness::new(cp).await?;
    h.reconcile().await?;
    h.reconcile().await?;
    let first = h.fingerprint().await?;
    let c = drifted(&first).context("no condition")?;
    ensure!(
        c.reason == REASON_STABLE,
        "after a comparison: {c:?}, want DigestStable"
    );
    for _ in 0..5 {
        h.clock.advance(SignedDuration::from_mins(1));
        h.reconcile().await?;
    }
    let again = h.fingerprint().await?;
    let (fs, as_) = (first.status.unwrap(), again.status.clone().unwrap());
    ensure!(fs.digest == as_.digest, "digest moved");
    ensure!(
        fs.captured_at == as_.captured_at,
        "capturedAt advanced without a change"
    );
    ensure!(
        first.metadata.resource_version == again.metadata.resource_version,
        "no-op reconcile rewrote the object (rv {:?} → {:?})",
        first.metadata.resource_version,
        again.metadata.resource_version
    );
    ensure!(
        again.metadata.generation == Some(1),
        "generation = {:?}: a status write moved it",
        again.metadata.generation
    );
    Ok(())
}

/// TestNodeFingerprint_DriftSetsConditionAndEmitsEvent, with the fake clock
/// and the event read back from events.k8s.io rather than a fake recorder.
async fn drift_sets_condition_and_emits_event(cp: &ControlPlane) -> anyhow::Result<()> {
    let h = Harness::new(cp).await?;
    h.reconcile().await?;
    let baseline = h.fingerprint().await?.status.unwrap().digest;

    let mut drifting = spark_labels(&h.node);
    drifting.insert("nvidia.com/gpu.count".into(), "2".into());
    h.relabel(drifting).await?;
    h.clock.advance(SignedDuration::from_hours(1));
    h.reconcile().await?;

    let fp = h.fingerprint().await?;
    let s = fp.status.clone().unwrap();
    ensure!(
        s.digest != baseline,
        "digest did not move with the accelerator count"
    );
    ensure!(
        s.captured_at.as_ref().map(|t| t.0) == Some(h.clock.get()),
        "capturedAt = {:?}, want the time of the change",
        s.captured_at
    );
    ensure!(s.gpus.len() == 2, "gpus = {}", s.gpus.len());
    let c = drifted(&fp).context("no condition")?;
    ensure!(
        c.status == "True" && c.reason == REASON_DIGEST_CHANGED,
        "condition = {c:?}"
    );
    ensure!(
        c.message.contains("gpu.count"),
        "message does not say what changed: {}",
        c.message
    );

    let evts = h.drift_events().await?;
    ensure!(evts.len() == 1, "events = {}, want exactly one", evts.len());
    let e = &evts[0];
    ensure!(
        e.type_.as_deref() == Some("Warning"),
        "event type = {:?}",
        e.type_
    );
    ensure!(
        e.note.as_deref().unwrap_or_default().contains(&h.node),
        "event does not name the node"
    );
    ensure!(
        e.regarding.as_ref().and_then(|r| r.name.as_deref())
            == Some(fingerprint_name(&h.node).as_str()),
        "event regards {:?}",
        e.regarding
    );
    Ok(())
}

/// TestNodeFingerprint_DriftIsStickyOnceRaised.
async fn drift_is_sticky_once_raised(cp: &ControlPlane) -> anyhow::Result<()> {
    let h = Harness::new(cp).await?;
    h.reconcile().await?;
    let mut drifting = spark_labels(&h.node);
    drifting.insert("nvidia.com/gpu.count".into(), "2".into());
    h.relabel(drifting).await?;
    h.reconcile().await?;
    let first_seen = drifted(&h.fingerprint().await?)
        .context("no condition")?
        .last_transition_time;

    for _ in 0..3 {
        h.clock.advance(SignedDuration::from_hours(1));
        h.reconcile().await?;
    }
    let c = drifted(&h.fingerprint().await?).context("no condition")?;
    ensure!(c.status == "True", "condition cleared itself: {c:?}");
    ensure!(
        c.last_transition_time == first_seen,
        "LastTransitionTime moved: {:?} → {:?}",
        first_seen,
        c.last_transition_time
    );
    let evts = h.drift_events().await?;
    ensure!(
        evts.len() == 1 && evts[0].series.is_none(),
        "a sticky condition re-emitted: {evts:?}"
    );
    Ok(())
}

/// TestNodeFingerprint_DigestSchemeChangeIsNotDrift: the stored digest is
/// rewritten by another writer through the real status subresource.
async fn digest_scheme_change_is_not_drift(cp: &ControlPlane) -> anyhow::Result<()> {
    let h = Harness::new(cp).await?;
    h.reconcile().await?;
    let mut fp = h.fingerprint().await?;
    fp.status.as_mut().unwrap().digest = format!("v0:{}", "0".repeat(64));
    h.fps()
        .replace_status(&fp.name_any(), &PostParams::default(), &fp)
        .await?;
    h.reconcile().await?;

    let after = h.fingerprint().await?;
    let s = after.status.clone().unwrap();
    ensure!(
        s.digest.starts_with(&format!("{DIGEST_SCHEME_VERSION}:")),
        "not re-baselined: {}",
        s.digest
    );
    let c = drifted(&after).context("no condition")?;
    ensure!(
        c.status == "False" && c.reason == REASON_SCHEME_CHANGED,
        "condition = {c:?}"
    );
    ensure!(
        h.drift_events().await?.is_empty(),
        "an operator-side scheme change emitted hardware events"
    );
    Ok(())
}

/// TestNodeFingerprint_RefusesToOverwriteAnotherNodesFingerprint.
async fn refuses_to_overwrite_another_nodes_fingerprint(cp: &ControlPlane) -> anyhow::Result<()> {
    let h = Harness::new(cp).await?;
    let squatter = NodeFingerprint {
        metadata: ObjectMeta {
            name: Some(fingerprint_name(&h.node)),
            namespace: Some(h.ns.clone()),
            ..Default::default()
        },
        spec: NodeFingerprintSpec {
            node_name: "some-other-node".into(),
        },
        status: None,
    };
    h.fps().create(&PostParams::default(), &squatter).await?;
    h.reconcile().await?;
    let fp = h.fingerprint().await?;
    ensure!(
        fp.spec.node_name == "some-other-node",
        "spec.nodeName overwritten"
    );
    ensure!(
        fp.status.is_none_or(|s| s.digest.is_empty()),
        "this node's hardware was written into another node's fingerprint"
    );
    Ok(())
}

/// Modelled on the Go envtest's conflictOnce cases: a competing writer takes
/// the resourceVersion out from under the drift status write. The lost write
/// must surface as a Conflict, must NOT emit the drift Event (an Event about a
/// status the apiserver never accepted), and the retry must converge on
/// exactly one Event and the drifted status.
async fn a_lost_status_write_emits_no_event_and_the_retry_converges(
    cp: &ControlPlane,
) -> anyhow::Result<()> {
    // Baseline first, with an ordinary client.
    let setup = Harness::new(cp).await?;
    setup.reconcile().await?;

    // Then a reconciler whose client loses its first status write.
    let admin = cp.client()?;
    let (ns, fp_name) = (setup.ns.clone(), fingerprint_name(&setup.node));
    let competed = Arc::new(AtomicBool::new(false));
    let competed_flag = competed.clone();
    let layer = ConflictOnce {
        fired: Arc::new(AtomicBool::new(false)),
        compete: Arc::new(move || {
            let (admin, ns, fp_name, flag) = (
                admin.clone(),
                ns.clone(),
                fp_name.clone(),
                competed_flag.clone(),
            );
            async move {
                let fps: Api<NodeFingerprint> = Api::namespaced(admin, &ns);
                let mut fp = fps.get(&fp_name).await.expect("competitor read");
                fp.annotations_mut().insert(
                    "spike.test/competing-writer".into(),
                    Timestamp::now().to_string(),
                );
                fps.replace(&fp_name, &PostParams::default(), &fp)
                    .await
                    .expect("competitor write");
                flag.store(true, Ordering::SeqCst);
            }
            .boxed()
        }),
    };
    let conflicting = ClientBuilder::try_from(cp.config.clone())?
        .with_layer(&layer)
        .build();
    let mut ctx = Ctx::new(conflicting, setup.ns.clone());
    ctx.now = setup.clock.clock();
    let h = Harness {
        ctx: Arc::new(ctx),
        ..setup
    };

    let mut drifting = spark_labels(&h.node);
    drifting.insert("nvidia.com/gpu.count".into(), "2".into());
    h.relabel(drifting).await?;

    match h.reconcile().await {
        Err(e) if e.is_conflict() => {}
        other => {
            bail!("first drift reconcile = {other:?}, want a 409 Conflict from the real apiserver")
        }
    }
    ensure!(
        competed.load(Ordering::SeqCst),
        "the competing writer never ran"
    );
    let c = drifted(&h.fingerprint().await?).context("no condition")?;
    ensure!(
        c.status == "False",
        "the lost write is visible on the apiserver: {c:?}"
    );
    ensure!(
        h.drift_events().await?.is_empty(),
        "a drift Event was emitted for a status write the apiserver rejected"
    );

    h.reconcile().await?;
    let fp = h.fingerprint().await?;
    let c = drifted(&fp).context("no condition")?;
    ensure!(
        c.status == "True" && c.reason == REASON_DIGEST_CHANGED,
        "retry did not converge: {c:?}"
    );
    ensure!(
        fp.annotations().contains_key("spike.test/competing-writer"),
        "the competitor's write was clobbered"
    );
    ensure!(
        h.drift_events().await?.len() == 1,
        "want exactly one drift Event after the retry"
    );
    Ok(())
}

/// The full kube-rs Controller, not a direct reconcile call: a new node is
/// fingerprinted through the watch, and a DELETED fingerprint is recaptured
/// through the NodeFingerprint → Node mapping (nodeForFingerprint in Go).
/// Also asserts no owner reference, which is what keeps the fingerprint alive
/// after its node is deleted — envtest runs no garbage collector, so the
/// reference's absence is the only thing a real-apiserver test can check.
async fn controller_recaptures_a_deleted_fingerprint(cp: &ControlPlane) -> anyhow::Result<()> {
    let h = Harness::new(cp).await?;
    let ctx = Arc::new(Ctx::new(cp.client()?, h.ns.clone()));
    let task = tokio::spawn(controller::run(ctx));
    let result = async {
        let original = wait_for_fingerprint(&h, None)
            .await
            .context("controller never fingerprinted the node")?;
        ensure!(
            original
                .metadata
                .owner_references
                .as_ref()
                .is_none_or(Vec::is_empty),
            "fingerprint is owned by something GC could delete it through"
        );

        h.fps()
            .delete(&original.name_any(), &DeleteParams::default())
            .await?;
        let recaptured = wait_for_fingerprint(&h, original.metadata.uid.clone())
            .await
            .context("deleted fingerprint was never recaptured")?;
        let (o, r) = (original.status.unwrap(), recaptured.status.clone().unwrap());
        ensure!(
            o.digest == r.digest,
            "recaptured digest differs on unchanged hardware"
        );
        let c = drifted(&recaptured).context("no condition")?;
        // A live controller reconciles again on its own status write, so the
        // fresh baseline may already have settled to DigestStable; either is a
        // clean baseline, a True is not.
        ensure!(
            c.status == "False"
                && (c.reason == REASON_BASELINE_CAPTURED || c.reason == REASON_STABLE),
            "recapture inherited state: {c:?}"
        );

        Api::<Node>::all(h.admin.clone())
            .delete(&h.node, &DeleteParams::default())
            .await?;
        tokio::time::sleep(Duration::from_millis(500)).await;
        ensure!(
            h.fps().get_opt(&recaptured.name_any()).await?.is_some(),
            "the fingerprint went with its node"
        );
        Ok(())
    }
    .await;
    task.abort();
    result
}

/// Poll the apiserver for a fingerprint with a digest whose uid differs from
/// `not_uid`.
async fn wait_for_fingerprint(
    h: &Harness,
    not_uid: Option<String>,
) -> anyhow::Result<NodeFingerprint> {
    for _ in 0..100 {
        if let Some(fp) = h.fps().get_opt(&fingerprint_name(&h.node)).await? {
            let has_digest = fp.status.as_ref().is_some_and(|s| !s.digest.is_empty());
            if has_digest && fp.metadata.uid != not_uid {
                return Ok(fp);
            }
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    bail!("timed out")
}

// ─── Runner ───────────────────────────────────────────────────────────────────

type Case = for<'a> fn(&'a ControlPlane) -> BoxFuture<'a, anyhow::Result<()>>;

macro_rules! cases {
    ($($name:ident),* $(,)?) => {
        vec![$((stringify!($name), (|cp| $name(cp).boxed()) as Case)),*]
    };
}

fn main() {
    let args: Vec<String> = std::env::args()
        .skip(1)
        .filter(|a| !a.starts_with('-'))
        .collect();
    let Some(assets) = std::env::var_os("KUBEBUILDER_ASSETS").filter(|v| !v.is_empty()) else {
        let msg = "envtest control-plane binaries not found: set KUBEBUILDER_ASSETS (make envtest-assets)";
        if std::env::var("BURNIN_ENVTEST").as_deref() == Ok("required") {
            eprintln!("FATAL: {msg} — BURNIN_ENVTEST=required forbids skipping");
            std::process::exit(1);
        }
        println!("SKIP envtest: {msg}");
        return;
    };
    let crd = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../../config/crd/burnin.glimmer.ai_nodefingerprints.yaml");

    let rt = tokio::runtime::Runtime::new().expect("runtime");
    let failed = rt.block_on(async {
        let start = std::time::Instant::now();
        let cp = match ControlPlane::start(PathBuf::from(assets).as_path(), &crd).await {
            Ok(cp) => cp,
            Err(e) => {
                eprintln!("FATAL: could not start the control plane: {e:#}");
                return 1;
            }
        };
        println!("control plane up in {:.1?}", start.elapsed());

        let all = cases![
            captures_the_nodes_identity,
            digest_is_stable_and_does_not_churn_the_object,
            drift_sets_condition_and_emits_event,
            drift_is_sticky_once_raised,
            digest_scheme_change_is_not_drift,
            refuses_to_overwrite_another_nodes_fingerprint,
            a_lost_status_write_emits_no_event_and_the_retry_converges,
            controller_recaptures_a_deleted_fingerprint,
        ];
        let mut failed = 0;
        let mut ran = 0;
        for (name, case) in all {
            if !args.is_empty() && !args.iter().any(|a| name.contains(a.as_str())) {
                continue;
            }
            ran += 1;
            let t = std::time::Instant::now();
            match AssertUnwindSafe(case(&cp)).catch_unwind().await {
                Ok(Ok(())) => println!("test {name} ... ok ({:.2?})", t.elapsed()),
                Ok(Err(e)) => {
                    failed += 1;
                    println!("test {name} ... FAILED\n    {e:#}");
                }
                Err(_) => {
                    failed += 1;
                    println!("test {name} ... PANICKED");
                }
            }
        }
        println!(
            "\nenvtest: {} passed; {failed} failed; total {:.1?}",
            ran - failed,
            start.elapsed()
        );
        failed
    });
    std::process::exit(if failed == 0 { 0 } else { 1 });
}
