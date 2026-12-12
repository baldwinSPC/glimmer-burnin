//! The pure half of the NodeFingerprint reconciler: observation, digest, drift
//! classification and naming. A line-for-line port of the corresponding parts
//! of internal/controller/nodefingerprint_controller.go; the Go comments that
//! explain WHY are not repeated here — read them there.

use std::collections::{BTreeMap, BTreeSet};

use k8s_openapi::api::core::v1::Node;
use k8s_openapi::apimachinery::pkg::apis::meta::v1::{Condition, Time};
use sha2::{Digest, Sha256};

use crate::api::*;
use crate::quantity;

pub const DIGEST_SCHEME_VERSION: &str = "v1";
const MAX_GPUS_PER_FINGERPRINT: i64 = 64;

// ─── Observation ──────────────────────────────────────────────────────────────

pub fn observe_node(node: &Node) -> NodeFingerprintStatus {
    let labels = node.metadata.labels.clone().unwrap_or_default();
    let info = node.status.as_ref().and_then(|s| s.node_info.as_ref());
    NodeFingerprintStatus {
        os_image: info.map(|i| i.os_image.clone()).unwrap_or_default(),
        kernel: info.map(|i| i.kernel_version.clone()).unwrap_or_default(),
        labels: salient_labels(&labels),
        gpus: gpus_from(node, &labels),
        nics: nics_from_labels(&labels),
        ..Default::default()
    }
}

pub fn same_observation(a: &NodeFingerprintStatus, b: &NodeFingerprintStatus) -> bool {
    a.os_image == b.os_image
        && a.kernel == b.kernel
        && a.digest == b.digest
        && a.labels == b.labels
        && a.gpus == b.gpus
        && a.nics == b.nics
}

const SALIENT_LABEL_KEYS: &[&str] = &[
    "kubernetes.io/arch",
    "beta.kubernetes.io/arch",
    "node.kubernetes.io/instance-type",
    "beta.kubernetes.io/instance-type",
];

const SALIENT_LABEL_NAME_PREFIXES: &[&str] = &[
    "accelerator",
    "board.",
    "board-",
    "cpu.",
    "cpu-",
    "cuda.",
    "cuda-",
    "gpu.",
    "gpu-",
    "gpus.",
    "hw.",
    "hw-",
    "infiniband",
    "kernel-version.",
    "memory.",
    "memory-",
    "mig.",
    "mig-",
    "nic.",
    "nic-",
    "nvlink",
    "pci-",
    "rdma.",
    "rdma-",
    "rocm.",
    "rocm-",
    "system-os",
];

pub fn is_salient_label(key: &str) -> bool {
    let (domain, name) = split_label_key(key);
    if domain == "burnin.glimmer.ai" || domain.ends_with(".burnin.glimmer.ai") {
        return false;
    }
    let name = name.to_lowercase();
    if name.starts_with("burnin") || name.contains("-burnin") || name.contains(".burnin") {
        return false;
    }
    if SALIENT_LABEL_KEYS.contains(&key) {
        return true;
    }
    SALIENT_LABEL_NAME_PREFIXES
        .iter()
        .any(|p| name.starts_with(p))
}

fn salient_labels(labels: &BTreeMap<String, String>) -> BTreeMap<String, String> {
    labels
        .iter()
        .filter(|(k, _)| is_salient_label(k))
        .map(|(k, v)| (k.clone(), v.clone()))
        .collect()
}

fn split_label_key(key: &str) -> (&str, &str) {
    key.split_once('/').unwrap_or(("", key))
}

fn is_non_vendor_domain(domain: &str) -> bool {
    domain.is_empty()
        || domain == "kubernetes.io"
        || domain.ends_with(".kubernetes.io")
        || domain == "glimmer.ai"
        || domain.ends_with(".glimmer.ai")
}

pub fn vendor_from_domain(domain: &str) -> String {
    let lower = domain.to_lowercase();
    let labels: Vec<&str> = lower.split('.').collect();
    let labels = if labels.len() > 2 {
        &labels[labels.len() - 2..]
    } else {
        &labels[..]
    };
    labels[0].to_string()
}

#[derive(Default, Clone)]
struct GpuFacts {
    vendor: String,
    model: String,
    arch: String,
    family: String,
    driver: String,
    driver_major: String,
    driver_minor: String,
    driver_rev: String,
    memory: String,
    count: String,
}

impl GpuFacts {
    fn field(&mut self, name: &str) -> Option<&mut String> {
        Some(match name.to_lowercase().as_str() {
            "gpu.product" | "gpu.model" | "gpu.name" | "gpu-product" | "gpu-model" => {
                &mut self.model
            }
            "gpu.count" | "gpu-count" | "gpu.replicas" => &mut self.count,
            "gpu.memory" | "gpu-memory" | "gpu.vram" => &mut self.memory,
            "gpu.arch"
            | "gpu-arch"
            | "gpu.architecture"
            | "gpu.compute-capability"
            | "cuda.compute-capability" => &mut self.arch,
            "gpu.family" | "gpu-family" => &mut self.family,
            "gpu.vendor" | "gpu-vendor" => &mut self.vendor,
            "gpu.driver-version" | "gpu.driver" | "gpu.driver.version" | "cuda.driver-version" => {
                &mut self.driver
            }
            "cuda.driver.major" | "gpu.driver.major" => &mut self.driver_major,
            "cuda.driver.minor" | "gpu.driver.minor" => &mut self.driver_minor,
            "cuda.driver.rev" | "gpu.driver.rev" => &mut self.driver_rev,
            _ => return None,
        })
    }

    fn fill_from(&mut self, other: &GpuFacts) {
        for (mine, theirs) in [
            (&mut self.model, &other.model),
            (&mut self.arch, &other.arch),
            (&mut self.family, &other.family),
            (&mut self.memory, &other.memory),
            (&mut self.count, &other.count),
            (&mut self.driver, &other.driver),
        ] {
            if mine.is_empty() {
                mine.clone_from(theirs);
            }
        }
        if self.driver_major.is_empty() {
            self.driver_major.clone_from(&other.driver_major);
            self.driver_minor.clone_from(&other.driver_minor);
            self.driver_rev.clone_from(&other.driver_rev);
        }
    }

    fn driver_version(&self) -> String {
        if !self.driver.is_empty() {
            return self.driver.clone();
        }
        [&self.driver_major, &self.driver_minor, &self.driver_rev]
            .into_iter()
            .take_while(|p| !p.is_empty())
            .cloned()
            .collect::<Vec<_>>()
            .join(".")
    }
}

fn gpus_from(node: &Node, labels: &BTreeMap<String, String>) -> Vec<GpuInfo> {
    let gpus = gpus_from_labels(labels);
    if !gpus.is_empty() {
        return gpus;
    }
    let empty = BTreeMap::new();
    let allocatable = node
        .status
        .as_ref()
        .and_then(|s| s.allocatable.as_ref())
        .unwrap_or(&empty);
    gpus_from_allocatable(allocatable)
}

const ACCELERATOR_RESOURCE_NAMES: &[&str] = &[
    "gpu",
    "gpu.shared",
    "i915",
    "i915_monitoring",
    "xe",
    "npu",
    "tpu",
    "accelerator",
];

fn is_accelerator_domain(domain: &str) -> bool {
    let lower = domain.to_lowercase();
    let first = lower.split('.').next().unwrap_or("");
    matches!(first, "gpu" | "accelerator" | "npu" | "tpu")
}

pub fn gpus_from_allocatable(
    allocatable: &BTreeMap<String, k8s_openapi::apimachinery::pkg::api::resource::Quantity>,
) -> Vec<GpuInfo> {
    let mut groups: Vec<(String, i64)> = Vec::new();
    for (name, qty) in allocatable {
        let (domain, res) = split_label_key(name);
        if domain.is_empty() || is_non_vendor_domain(domain) {
            continue;
        }
        if !ACCELERATOR_RESOURCE_NAMES.contains(&res.to_lowercase().as_str())
            && !is_accelerator_domain(domain)
        {
            continue;
        }
        let Some(n) = quantity::parse(&qty.0).and_then(|q| q.as_int64()) else {
            continue;
        };
        if n <= 0 || n > MAX_GPUS_PER_FINGERPRINT {
            continue;
        }
        groups.push((vendor_from_domain(domain), n));
    }
    groups.sort_by(|a, b| a.0.cmp(&b.0));
    let mut out = Vec::new();
    for (vendor, count) in groups {
        for _ in 0..count {
            out.push(GpuInfo {
                index: out.len() as i32,
                vendor: vendor.clone(),
                ..Default::default()
            });
        }
    }
    out
}

pub fn gpus_from_labels(labels: &BTreeMap<String, String>) -> Vec<GpuInfo> {
    let mut by_domain: BTreeMap<&str, GpuFacts> = BTreeMap::new();
    let mut unattributed = GpuFacts::default();
    for (k, v) in labels {
        let (domain, name) = split_label_key(k);
        let target = if is_non_vendor_domain(domain) {
            &mut unattributed
        } else {
            by_domain.entry(domain).or_insert_with(|| GpuFacts {
                vendor: vendor_from_domain(domain),
                ..Default::default()
            })
        };
        if let Some(slot) = target.field(name) {
            slot.clone_from(v);
        }
    }
    let mut groups: Vec<GpuFacts> = by_domain
        .into_values()
        .filter(|f| !f.model.is_empty() || !f.count.is_empty())
        .collect();
    if groups.is_empty() && (!unattributed.model.is_empty() || !unattributed.count.is_empty()) {
        groups.push(unattributed.clone());
    }
    if groups.len() == 1 {
        groups[0].fill_from(&unattributed);
    }
    groups.sort_by(|a, b| (&a.vendor, &a.model).cmp(&(&b.vendor, &b.model)));

    let mut out = Vec::new();
    for f in &groups {
        let n = match gpu_count(&f.count) {
            Some(n) => n,
            None if f.model.is_empty() && f.arch.is_empty() && f.memory.is_empty() => continue,
            None => 1,
        };
        let arch = if f.arch.is_empty() {
            &f.family
        } else {
            &f.arch
        };
        for _ in 0..n {
            out.push(GpuInfo {
                index: out.len() as i32,
                vendor: f.vendor.clone(),
                model: f.model.clone(),
                arch: arch.clone(),
                memory_bytes: parse_gpu_memory_bytes(&f.memory),
                driver_ver: f.driver_version(),
            });
        }
    }
    out
}

fn gpu_count(raw: &str) -> Option<i64> {
    let n: i64 = raw.parse().ok()?;
    (0..=MAX_GPUS_PER_FINGERPRINT).contains(&n).then_some(n)
}

pub fn parse_gpu_memory_bytes(v: &str) -> i64 {
    if v.is_empty() {
        return 0;
    }
    if let Ok(n) = v.parse::<i64>() {
        const MIB: i64 = 1 << 20;
        if n <= 0 || n > (1i64 << 62) / MIB {
            return 0;
        }
        return n * MIB;
    }
    match quantity::parse(v) {
        Some(q) if q.sign() > 0 => q.value().unwrap_or(0),
        _ => 0,
    }
}

pub fn nics_from_labels(labels: &BTreeMap<String, String>) -> Vec<NicInfo> {
    let mut by_device: BTreeMap<String, NicInfo> = BTreeMap::new();
    for (k, v) in labels {
        let (_, name) = split_label_key(k);
        let lower = name.to_lowercase();
        let Some(rest) = lower.strip_prefix("nic.") else {
            continue;
        };
        let Some(i) = rest.rfind('.') else { continue };
        if i == 0 || i == rest.len() - 1 {
            continue;
        }
        let (device, field) = (&rest[..i], &rest[i + 1..]);
        let nic = by_device
            .entry(device.to_string())
            .or_insert_with(|| NicInfo {
                name: device.to_string(),
                ..Default::default()
            });
        match field {
            "role" => nic.role = v.clone(),
            "pci-vendor" | "pcivendor" => nic.pci_vendor = v.clone(),
            "model" => nic.model = v.clone(),
            "rdma-device" | "rdmadevice" => nic.rdma_device = v.clone(),
            "link-layer" | "linklayer" => nic.link_layer = v.clone(),
            "speed-mbps" | "speedmbps" => nic.speed_mbps = parse_i32(v),
            "mtu" => nic.mtu = parse_i32(v),
            _ => {}
        }
    }
    by_device.into_values().collect()
}

fn parse_i32(v: &str) -> i32 {
    v.parse::<i32>().ok().filter(|n| *n >= 0).unwrap_or(0)
}

// ─── Digest ───────────────────────────────────────────────────────────────────

pub fn fingerprint_digest(s: &NodeFingerprintStatus) -> String {
    let mut h = Sha256::new();
    let mut add = |key: &str, value: &str| {
        h.update(key.as_bytes());
        h.update([0u8]);
        h.update(value.as_bytes());
        h.update([0u8]);
    };
    add("scheme", DIGEST_SCHEME_VERSION);
    add("osImage", &s.os_image);
    add("kernel", &s.kernel);
    for (k, v) in &s.labels {
        add(&format!("label:{k}"), v);
    }
    for g in &s.gpus {
        add(
            "gpu",
            &format!(
                "{}|{}|{}|{}|{}|{}",
                g.index, g.vendor, g.model, g.arch, g.memory_bytes, g.driver_ver
            ),
        );
    }
    for n in &s.nics {
        add(
            "nic",
            &format!(
                "{}|{}|{}|{}|{}|{}|{}|{}",
                n.name,
                n.role,
                n.pci_vendor,
                n.model,
                n.rdma_device,
                n.link_layer,
                n.speed_mbps,
                n.mtu
            ),
        );
    }
    format!("{DIGEST_SCHEME_VERSION}:{}", hex::encode(h.finalize()))
}

fn digest_scheme(digest: &str) -> &str {
    digest.split_once(':').map(|(s, _)| s).unwrap_or("")
}

// ─── Drift ────────────────────────────────────────────────────────────────────

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Drift {
    Baseline,
    Stable,
    Changed,
    Incomparable,
}

pub fn classify(stored: &str, current: &str) -> Drift {
    if stored.is_empty() {
        Drift::Baseline
    } else if stored == current {
        Drift::Stable
    } else if digest_scheme(stored) != digest_scheme(current) {
        Drift::Incomparable
    } else {
        Drift::Changed
    }
}

/// `meta.SetStatusCondition`, which k8s-openapi does not provide. Unlike the Go
/// helper — which stamps LastTransitionTime from the wall clock even when the
/// reconciler has an injected one — this takes the reconciler's clock.
pub fn set_status_condition(conditions: &mut Vec<Condition>, new: Condition) {
    match conditions.iter_mut().find(|c| c.type_ == new.type_) {
        None => conditions.push(new),
        Some(existing) => {
            if existing.status != new.status {
                existing.status = new.status;
                existing.last_transition_time = new.last_transition_time;
            }
            existing.reason = new.reason;
            existing.message = new.message;
            existing.observed_generation = new.observed_generation;
        }
    }
}

pub fn apply_drift_condition(
    status: &mut NodeFingerprintStatus,
    drift: Drift,
    change: &str,
    generation: i64,
    now: &Time,
) {
    let already_true = status
        .condition(CONDITION_DRIFTED)
        .is_some_and(|c| c.status == "True");
    if drift != Drift::Changed && already_true {
        return;
    }
    let (status_value, reason, message) = match drift {
        Drift::Baseline => (
            "False",
            REASON_BASELINE_CAPTURED,
            "baseline captured; there is no earlier fingerprint to compare against".to_string(),
        ),
        Drift::Stable => (
            "False",
            REASON_STABLE,
            "salient hardware identity is unchanged since the baseline".to_string(),
        ),
        Drift::Incomparable => (
            "False",
            REASON_SCHEME_CHANGED,
            "stored digest was produced by a different digest scheme; re-baselined without any claim about the hardware".to_string(),
        ),
        Drift::Changed => (
            "True",
            REASON_DIGEST_CHANGED,
            clamp_condition_message(&format!(
                "salient hardware identity changed since the baseline: {change}"
            )),
        ),
    };
    set_status_condition(
        &mut status.conditions,
        Condition {
            type_: CONDITION_DRIFTED.into(),
            status: status_value.into(),
            reason: reason.into(),
            message,
            observed_generation: Some(generation),
            last_transition_time: now.clone(),
        },
    );
}

pub fn describe_drift(before: &NodeFingerprintStatus, after: &NodeFingerprintStatus) -> String {
    let mut parts = Vec::new();
    if before.kernel != after.kernel {
        parts.push(format!(
            "kernel {} → {}",
            or_none(&before.kernel),
            or_none(&after.kernel)
        ));
    }
    if before.os_image != after.os_image {
        parts.push(format!(
            "osImage {} → {}",
            or_none(&before.os_image),
            or_none(&after.os_image)
        ));
    }
    let (b, a) = (summarize_gpus(&before.gpus), summarize_gpus(&after.gpus));
    if b != a {
        parts.push(format!("gpus {b} → {a}"));
    }
    let (b, a) = (summarize_nics(&before.nics), summarize_nics(&after.nics));
    if b != a {
        parts.push(format!("nics {b} → {a}"));
    }
    let keys: BTreeSet<&String> = before.labels.keys().chain(after.labels.keys()).collect();
    for k in keys {
        match (before.labels.get(k), after.labels.get(k)) {
            (Some(b), None) => parts.push(format!("label {k}={b} removed")),
            (None, Some(a)) => parts.push(format!("label {k}={a} added")),
            (Some(b), Some(a)) if b != a => parts.push(format!("label {k} {b} → {a}")),
            _ => {}
        }
    }
    if parts.is_empty() {
        return "no field-level difference is visible; the digest scheme covers facts not reproduced in status".into();
    }
    parts.join("; ")
}

fn or_none(s: &str) -> &str {
    if s.is_empty() { "(none)" } else { s }
}

/// Go slices the string at byte 1023, which can cut a multi-byte rune in half
/// and write invalid UTF-8 into a condition. Rust's `&s[..n]` would PANIC
/// there, so the port is forced to find the char boundary — a behavioural
/// difference the type system surfaced.
fn clamp_condition_message(s: &str) -> String {
    const LIMIT: usize = 1024;
    if s.len() <= LIMIT {
        return s.to_string();
    }
    let mut cut = LIMIT - 1;
    while !s.is_char_boundary(cut) {
        cut -= 1;
    }
    format!("{}…", &s[..cut])
}

fn summarize_gpus(gpus: &[GpuInfo]) -> String {
    if gpus.is_empty() {
        return "(none)".into();
    }
    let mut counts: BTreeMap<String, usize> = BTreeMap::new();
    for g in gpus {
        let key = [g.vendor.as_str(), g.model.as_str(), g.arch.as_str()]
            .join(" ")
            .trim()
            .to_string();
        let key = if key.is_empty() {
            "(unidentified)".to_string()
        } else {
            key
        };
        *counts.entry(key).or_default() += 1;
    }
    counts
        .iter()
        .map(|(k, n)| format!("{n}×{k}"))
        .collect::<Vec<_>>()
        .join(", ")
}

fn summarize_nics(nics: &[NicInfo]) -> String {
    if nics.is_empty() {
        return "(none)".into();
    }
    nics.iter()
        .map(|n| {
            if n.role.is_empty() {
                n.name.clone()
            } else {
                format!("{}/{}", n.name, n.role)
            }
        })
        .collect::<Vec<_>>()
        .join(", ")
}

// ─── Naming ───────────────────────────────────────────────────────────────────

/// `validation.IsDNS1123Subdomain`, which also has no k8s-openapi equivalent.
fn is_dns1123_subdomain(s: &str) -> bool {
    if s.is_empty() || s.len() > 253 {
        return false;
    }
    s.split('.').all(|label| {
        let b = label.as_bytes();
        !b.is_empty()
            && b.iter()
                .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || *c == b'-')
            && b[0] != b'-'
            && b[b.len() - 1] != b'-'
    })
}

pub fn fingerprint_name(node: &str) -> String {
    const MAX_SANITISED: usize = 190;
    if is_dns1123_subdomain(node) {
        return node.to_string();
    }
    let mapped: String = node
        .to_lowercase()
        .chars()
        .map(|c| {
            if c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-' || c == '.' {
                c
            } else {
                '-'
            }
        })
        .collect();
    let trim = |s: &str| s.trim_matches(|c| c == '-' || c == '.').to_string();
    let mut sanitised = trim(&mapped);
    if sanitised.len() > MAX_SANITISED {
        sanitised = trim(&sanitised[..MAX_SANITISED]);
    }
    let sum = Sha256::digest(node.as_bytes());
    let suffix = hex::encode(&sum[..8]);
    if sanitised.is_empty() {
        format!("node-{suffix}")
    } else {
        format!("{sanitised}-{suffix}")
    }
}

#[cfg(test)]
mod tests {
    //! Pure-logic ports of the Go unit tests, plus golden values produced by
    //! the Go implementation, so parity is checked byte for byte rather than
    //! asserted.
    use super::*;
    use k8s_openapi::api::core::v1::{NodeStatus, NodeSystemInfo};
    use k8s_openapi::apimachinery::pkg::api::resource::Quantity;
    use kube::api::ObjectMeta;

    pub fn labels(pairs: &[(&str, &str)]) -> BTreeMap<String, String> {
        pairs
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect()
    }

    fn spark_node() -> Node {
        Node {
            metadata: ObjectMeta {
                name: Some("spark-a".into()),
                labels: Some(labels(&[
                    ("kubernetes.io/hostname", "spark-a"),
                    ("kubernetes.io/arch", "arm64"),
                    ("nvidia.com/gpu.product", "NVIDIA GB10"),
                    ("nvidia.com/gpu.count", "1"),
                    ("nvidia.com/gpu.memory", "131072"),
                    ("glimmer.ai/gpu-arch", "sm_121"),
                    ("glimmer.ai/hw-class", "dgx-spark"),
                ])),
                ..Default::default()
            },
            status: Some(NodeStatus {
                node_info: Some(NodeSystemInfo {
                    kernel_version: "6.11.0-1014-nvidia".into(),
                    os_image: "Ubuntu 24.04 LTS".into(),
                    architecture: "arm64".into(),
                    ..Default::default()
                }),
                ..Default::default()
            }),
            ..Default::default()
        }
    }

    // Golden values printed by the Go implementation at the commit this spike
    // branched from (a temporary test calling fingerprintDigest/fingerprintName).
    #[test]
    fn digest_matches_go_for_the_spark_fixture() {
        let s = observe_node(&spark_node());
        assert_eq!(
            fingerprint_digest(&s),
            "v1:a5690b192e4f6f4fa4cc19e6bc718292f1350534561cafe08cae166331d9126b"
        );
    }

    #[test]
    fn digest_matches_go_for_driver_memory_nic_and_verdict_labels() {
        // nfpNode() in Go: the same kubelet-reported system info as spark-a.
        let node = Node {
            status: spark_node().status,
            metadata: ObjectMeta {
                labels: Some(labels(&[
                    ("nvidia.com/gpu.product", "NVIDIA H100 80GB HBM3"),
                    ("nvidia.com/gpu.count", "2"),
                    ("nvidia.com/gpu.memory", "16Gi"),
                    ("nvidia.com/cuda.driver.major", "570"),
                    ("nvidia.com/cuda.driver.minor", "86"),
                    ("nvidia.com/cuda.driver.rev", "15"),
                    ("glimmer.ai/nic.enp1s0f0.role", "fabric"),
                    ("glimmer.ai/nic.enp1s0f0.speed-mbps", "400000"),
                    ("glimmer.ai/nic.eth0.mtu", "9000"),
                    ("kubernetes.io/arch", "amd64"),
                    ("burnin.glimmer.ai/verdict", "pass"),
                ])),
                ..Default::default()
            },
            ..Default::default()
        };
        let s = observe_node(&node);
        assert_eq!(s.gpus[0].memory_bytes, 17179869184);
        assert_eq!(s.gpus[0].driver_ver, "570.86.15");
        assert_eq!(
            fingerprint_digest(&s),
            "v1:c2d439e973b9b68bfbfa94b40db4702b8e6b74eb5d78fedaab0c7f282c90338b"
        );
    }

    #[test]
    fn digest_matches_go_for_an_allocatable_only_node() {
        let alloc: BTreeMap<String, Quantity> = [
            ("cpu", "64"),
            ("gpu.intel.com/xe", "3"),
            ("amd.com/gpu", "1k"),
            ("nvidia.com/gpu", "2"),
        ]
        .into_iter()
        .map(|(k, v)| (k.to_string(), Quantity(v.into())))
        .collect();
        let node = Node {
            status: Some(NodeStatus {
                allocatable: Some(alloc),
                ..Default::default()
            }),
            ..Default::default()
        };
        let s = observe_node(&node);
        assert_eq!(s.gpus.len(), 5);
        assert_eq!(
            fingerprint_digest(&s),
            "v1:f0ac0cdb9be364a27c73f3ae2d2ab96154ec2f522bfcfc20534b01186ed3ed7b"
        );
    }

    #[test]
    fn fingerprint_name_matches_go() {
        assert_eq!(fingerprint_name("spark-a"), "spark-a");
        assert_eq!(
            fingerprint_name("gpu-node-01.rack7.dc2.example.com"),
            "gpu-node-01.rack7.dc2.example.com"
        );
        assert_eq!(fingerprint_name("Node_A"), "node-a-15e2a82c45630138");
        assert_eq!(fingerprint_name("node a"), "node-a-4b1c42f33ed7f5ab");
        assert_eq!(fingerprint_name("_"), "node-d2e2adf7177b7a8a");
        assert_eq!(
            fingerprint_name(&"x".repeat(400)),
            format!("{}-7b0bd700ce066ef3", "x".repeat(190))
        );
    }

    #[test]
    fn gpu_memory_matches_go() {
        for (v, want) in [
            ("1.5Gi", 1610612736),
            ("16G", 16000000000),
            ("100M", 100000000),
            ("0.5", 1),
            ("1e3", 1000),
            ("12345", 12944670720),
        ] {
            assert_eq!(parse_gpu_memory_bytes(v), want, "{v}");
        }
    }

    #[test]
    fn vendor_survives_a_subdomained_publisher() {
        for (domain, want) in [
            ("gpu.intel.com", "intel"),
            ("nvidia.com", "nvidia"),
            ("accel.habana.ai", "habana"),
            ("a.b.c.example.org", "example"),
            ("some-new-npu.dev", "some-new-npu"),
        ] {
            assert_eq!(vendor_from_domain(domain), want);
        }
    }

    #[test]
    fn implausible_gpu_count_does_not_inflate_status() {
        let gpus = gpus_from_labels(&labels(&[
            ("nvidia.com/gpu.product", "NVIDIA GB10"),
            ("nvidia.com/gpu.count", "1000000"),
        ]));
        assert_eq!(gpus.len(), 1);
        assert!(gpus_from_labels(&labels(&[("nvidia.com/gpu.count", "0")])).is_empty());
    }

    #[test]
    fn clamp_never_splits_a_rune() {
        let long = "→".repeat(600);
        let clamped = clamp_condition_message(&long);
        assert!(clamped.len() <= 1024 + "…".len());
        assert!(clamped.ends_with('…'));
    }
}
