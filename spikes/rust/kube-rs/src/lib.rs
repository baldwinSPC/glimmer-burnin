//! Spike: the NodeFingerprint reconciler ported to kube-rs. Not wired into any
//! image, the operator or required CI. See the PR that introduced it for the
//! measurements and the go/no-go.

pub mod api;
pub mod controller;
pub mod fingerprint;
pub mod quantity;
