//! The I/O half: the reconcile function and the watch wiring. Mirrors
//! NodeFingerprintReconciler.Reconcile / ensureFingerprint / SetupWithManager,
//! minus the orphaned-cordon reaper (see the PR for why it is out of scope).

use std::collections::hash_map::DefaultHasher;
use std::hash::{Hash, Hasher};
use std::sync::Arc;
use std::time::Duration;

use futures::StreamExt;
use k8s_openapi::api::core::v1::{Node, ObjectReference};
use k8s_openapi::apimachinery::pkg::apis::meta::v1::Time;
use k8s_openapi::jiff::Timestamp;
use kube::api::{Api, ObjectMeta, PostParams};
use kube::runtime::controller::Action;
use kube::runtime::events::{Event, EventType, Recorder, Reporter};
use kube::runtime::reflector::{self, ObjectRef};
use kube::runtime::{Controller, PredicateConfig, WatchStreamExt, watcher};
use kube::{Client, Resource, ResourceExt};
use tracing::{error, info};

use crate::api::*;
use crate::fingerprint::*;

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("kube: {0}")]
    Kube(#[from] kube::Error),
    #[error("serialize: {0}")]
    Json(#[from] serde_json::Error),
}

impl Error {
    pub fn is_conflict(&self) -> bool {
        matches!(self, Error::Kube(kube::Error::Api(s)) if s.code == 409)
    }
}

/// The injectable clock. Go's reconciler has `Now func() time.Time`; this is
/// the same thing with the Send + Sync a tokio task demands.
pub type Clock = Arc<dyn Fn() -> Timestamp + Send + Sync>;

pub struct Ctx {
    pub client: Client,
    pub namespace: String,
    pub now: Clock,
    /// None is tolerated, as in Go: the condition is still written.
    pub recorder: Option<Recorder>,
}

impl Ctx {
    pub fn new(client: Client, namespace: String) -> Self {
        let recorder = Recorder::new(
            client.clone(),
            Reporter {
                controller: "glimmer-burnin-nodefingerprint".into(),
                instance: None,
            },
        );
        Ctx {
            client,
            namespace,
            now: Arc::new(Timestamp::now),
            recorder: Some(recorder),
        }
    }

    /// metav1.Time serialises at second precision; truncating here keeps the
    /// in-memory value equal to what the apiserver hands back, so the no-op
    /// comparison is not defeated by nanoseconds.
    fn now(&self) -> Time {
        Time(Timestamp::from_second((self.now)().as_second()).expect("in range"))
    }
}

/// Reconcile one node. The node comes from the controller's reflector cache
/// (as it does from controller-runtime's informer cache in Go); the fingerprint
/// is read with a plain `Api::get`, which in kube-rs is ALWAYS an uncached
/// apiserver read — there is no cached client to fall back to by accident.
pub async fn reconcile(node: Arc<Node>, ctx: Arc<Ctx>) -> Result<Action, Error> {
    let fps: Api<NodeFingerprint> = Api::namespaced(ctx.client.clone(), &ctx.namespace);
    let node_name = node.name_any();

    let Some(mut fp) = ensure_fingerprint(&fps, &node_name, &ctx.namespace).await? else {
        return Ok(Action::await_change());
    };
    let generation = fp.metadata.generation.unwrap_or_default();

    let mut desired = observe_node(&node);
    desired.digest = fingerprint_digest(&desired);
    desired.observed_generation = generation;

    let before = fp.status.clone().unwrap_or_default();
    desired.conditions = before.conditions.clone();

    desired.captured_at = match &before.captured_at {
        Some(at) if same_observation(&before, &desired) => Some(at.clone()),
        _ => Some(ctx.now()),
    };

    let drift = classify(&before.digest, &desired.digest);
    let change = if drift == Drift::Changed {
        describe_drift(&before, &desired)
    } else {
        String::new()
    };
    apply_drift_condition(&mut desired, drift, &change, generation, &ctx.now());

    if before == desired {
        return Ok(Action::await_change());
    }
    fp.status = Some(desired);
    // PUT /status carrying the resourceVersion we read: a competing write in
    // between is a 409, exactly like client.Status().Update in Go.
    let written = fps
        .replace_status(&fp.name_any(), &PostParams::default(), &fp)
        .await?;

    if drift == Drift::Changed {
        info!(node = %node_name, fingerprint = %written.name_any(), %change, "node hardware identity drifted");
        if let Some(recorder) = &ctx.recorder {
            let note = format!(
                "hardware identity of node {node_name} changed since the baseline: {change} \
                 — verdicts recorded against the previous fingerprint no longer describe this node"
            );
            let ev = Event {
                type_: EventType::Warning,
                reason: EVENT_REASON_HARDWARE_DRIFT.into(),
                note: Some(truncate_note(note)),
                action: "Fingerprint".into(),
                secondary: None,
            };
            if let Err(e) = recorder.publish(&ev, &object_ref(&written)).await {
                // Go's recorder is fire-and-forget; an event failure must not
                // turn a durable status write into a reconcile error.
                error!(error = %e, "publishing drift event");
            }
        }
    }
    Ok(Action::await_change())
}

fn object_ref(fp: &NodeFingerprint) -> ObjectReference {
    let mut r = fp.object_ref(&());
    // object_ref leaves these as the dynamic type's; be explicit.
    r.api_version = Some(NodeFingerprint::api_version(&()).into());
    r.kind = Some(NodeFingerprint::kind(&()).into());
    r
}

/// events.k8s.io/v1 rejects a note over 1 KiB; Go's core/v1 Event message does
/// not have that limit. Another API difference the port had to absorb.
fn truncate_note(mut s: String) -> String {
    const LIMIT: usize = 1024;
    if s.len() > LIMIT {
        let mut cut = LIMIT - "…".len();
        while !s.is_char_boundary(cut) {
            cut -= 1;
        }
        s.truncate(cut);
        s.push('…');
    }
    s
}

async fn ensure_fingerprint(
    fps: &Api<NodeFingerprint>,
    node_name: &str,
    namespace: &str,
) -> Result<Option<NodeFingerprint>, Error> {
    let name = fingerprint_name(node_name);
    match fps.get_opt(&name).await? {
        None => {
            let fresh = NodeFingerprint {
                metadata: ObjectMeta {
                    name: Some(name),
                    namespace: Some(namespace.into()),
                    labels: Some([(LABEL_NODE.to_string(), node_name.to_string())].into()),
                    ..Default::default()
                },
                spec: NodeFingerprintSpec {
                    node_name: node_name.into(),
                },
                status: None,
            };
            // AlreadyExists propagates as an error, as in Go: the retry
            // re-reads what the other writer created.
            Ok(Some(fps.create(&PostParams::default(), &fresh).await?))
        }
        Some(fp) if fp.spec.node_name != node_name => {
            error!(
                fingerprint = %name, owner = %fp.spec.node_name, node = %node_name,
                "refusing to overwrite a NodeFingerprint that belongs to a different node"
            );
            Ok(None)
        }
        Some(fp) => Ok(Some(fp)),
    }
}

pub fn error_policy(_node: Arc<Node>, err: &Error, _ctx: Arc<Ctx>) -> Action {
    // controller-runtime gives every key an exponential per-item backoff for
    // free; kube-rs leaves the policy to the caller. A fixed short requeue is
    // enough for a spike and is a gap for a real port.
    if !err.is_conflict() {
        error!(error = %err, "reconcile failed");
    }
    Action::requeue(Duration::from_secs(1))
}

/// The predicate: the hash of everything an Update must change for the
/// reconciler to care. Equivalent to nodeIdentityChanged() in Go, expressed as
/// "hash the inputs" rather than "compare old with new".
pub fn node_identity_hash(node: &Node) -> Option<u64> {
    let mut h = DefaultHasher::new();
    node.metadata.labels.hash(&mut h);
    let info = node.status.as_ref().and_then(|s| s.node_info.as_ref());
    // NodeSystemInfo is not Hash; its JSON form is a stable stand-in.
    serde_json::to_string(&info)
        .unwrap_or_default()
        .hash(&mut h);
    node.metadata
        .annotations
        .as_ref()
        .and_then(|a| a.get(ANNOTATION_CORDON_OWNER))
        .hash(&mut h);
    Some(h.finish())
}

/// Build and drive the controller until the stream ends (shutdown signal).
pub async fn run(ctx: Arc<Ctx>) {
    let nodes: Api<Node> = Api::all(ctx.client.clone());
    let fps: Api<NodeFingerprint> = Api::namespaced(ctx.client.clone(), &ctx.namespace);
    let (reader, writer) = reflector::store();
    let node_stream = watcher(nodes, watcher::Config::default())
        .default_backoff()
        .reflect(writer)
        .applied_objects()
        .predicate_filter(node_identity_hash, PredicateConfig::default());

    let namespace = ctx.namespace.clone();
    Controller::for_stream(node_stream, reader)
        // A deleted or hand-edited fingerprint maps back to its node, so it is
        // recaptured (nodeForFingerprint in Go).
        .watches(
            fps,
            watcher::Config::default(),
            move |fp: NodeFingerprint| {
                (fp.namespace().as_deref() == Some(namespace.as_str())
                    && !fp.spec.node_name.is_empty())
                .then(|| ObjectRef::new(&fp.spec.node_name))
            },
        )
        .shutdown_on_signal()
        .run(reconcile, error_policy, ctx)
        .for_each(|res| async move {
            if let Err(e) = res {
                tracing::debug!(error = %e, "reconcile");
            }
        })
        .await;
}
