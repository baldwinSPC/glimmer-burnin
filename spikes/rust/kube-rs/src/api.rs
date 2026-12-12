//! The NodeFingerprint types, hand-written to mirror api/v1alpha1.
//!
//! The CRD the apiserver serves is the SHIPPED one in config/crd, applied by
//! the envtest harness; these types never generate a schema. That keeps the
//! comparison honest: a field spelled differently here is dropped by the real
//! apiserver's structural pruning and the tests see it.

use std::collections::BTreeMap;

use k8s_openapi::apimachinery::pkg::apis::meta::v1::{Condition, Time};
use kube::CustomResource;
use serde::{Deserialize, Serialize};

pub const GROUP: &str = "burnin.glimmer.ai";
pub const CONDITION_DRIFTED: &str = "Drifted";
pub const REASON_BASELINE_CAPTURED: &str = "BaselineCaptured";
pub const REASON_STABLE: &str = "DigestStable";
pub const REASON_DIGEST_CHANGED: &str = "DigestChanged";
pub const REASON_SCHEME_CHANGED: &str = "DigestSchemeChanged";
pub const EVENT_REASON_HARDWARE_DRIFT: &str = "HardwareDrift";
pub const ANNOTATION_CORDON_OWNER: &str = "burnin.glimmer.ai/cordon-owner";
pub const LABEL_NODE: &str = "burnin.glimmer.ai/node";

#[derive(CustomResource, Clone, Debug, Default, Deserialize, Serialize, PartialEq)]
#[kube(
    group = "burnin.glimmer.ai",
    version = "v1alpha1",
    kind = "NodeFingerprint",
    namespaced,
    status = "NodeFingerprintStatus",
    schema = "disabled"
)]
#[serde(rename_all = "camelCase")]
pub struct NodeFingerprintSpec {
    pub node_name: String,
}

fn is_zero_i64(v: &i64) -> bool {
    *v == 0
}
fn is_zero_i32(v: &i32) -> bool {
    *v == 0
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct GpuInfo {
    pub index: i32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub vendor: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub model: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub arch: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub memory_bytes: i64,
    #[serde(
        default,
        rename = "driverVersion",
        skip_serializing_if = "String::is_empty"
    )]
    pub driver_ver: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct NicInfo {
    pub name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub role: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub pci_vendor: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub model: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub rdma_device: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub link_layer: String,
    #[serde(default, skip_serializing_if = "is_zero_i32")]
    pub speed_mbps: i32,
    #[serde(default, skip_serializing_if = "is_zero_i32")]
    pub mtu: i32,
}

/// Every collection is a plain Vec/BTreeMap with `skip_serializing_if =
/// is_empty`, so "absent" and "empty" are one value. Go needs a comment and a
/// `nil` return to get the same round-trip equality (salientLabels); here it is
/// the type.
#[derive(Clone, Debug, Default, Deserialize, Serialize, PartialEq)]
#[serde(rename_all = "camelCase")]
pub struct NodeFingerprintStatus {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub captured_at: Option<Time>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub gpus: Vec<GpuInfo>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub nics: Vec<NicInfo>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub os_image: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub kernel: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub digest: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub observed_generation: i64,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
}

impl NodeFingerprintStatus {
    pub fn condition(&self, type_: &str) -> Option<&Condition> {
        self.conditions.iter().find(|c| c.type_ == type_)
    }
}
