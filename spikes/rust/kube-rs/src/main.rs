use std::sync::Arc;

use anyhow::{Context, bail};
use nodefingerprint_kube_rs::controller::{self, Ctx};

const SA_NAMESPACE_FILE: &str = "/var/run/secrets/kubernetes.io/serviceaccount/namespace";

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env().unwrap_or_else(|_| "info".into()),
        )
        .init();

    // Same rule as SetupWithManager: never guess where to write fingerprints.
    let namespace = match std::env::var("POD_NAMESPACE") {
        Ok(ns) if !ns.is_empty() => ns,
        _ => std::fs::read_to_string(SA_NAMESPACE_FILE)
            .context("NodeFingerprint namespace is unknown: set POD_NAMESPACE; refusing to guess")?
            .trim()
            .to_string(),
    };
    if namespace.is_empty() {
        bail!("NodeFingerprint namespace resolved to the empty string");
    }

    let client = kube::Client::try_default().await?;
    controller::run(Arc::new(Ctx::new(client, namespace))).await;
    Ok(())
}
