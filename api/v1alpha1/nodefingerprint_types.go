package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// NodeFingerprintSpec selects the node whose hardware identity is captured.
type NodeFingerprintSpec struct {
	// NodeName is the node this fingerprint describes.
	// +kubebuilder:validation:Required
	NodeName string `json:"nodeName"`
}

// GPUInfo is one accelerator as observed on the node.
type GPUInfo struct {
	Index       int32  `json:"index"`
	Vendor      string `json:"vendor,omitempty"` // nvidia|amd|intel|tenstorrent|unknown
	Model       string `json:"model,omitempty"`  // "NVIDIA GB10"
	Arch        string `json:"arch,omitempty"`   // "sm_121"
	MemoryBytes int64  `json:"memoryBytes,omitempty"`
	DriverVer   string `json:"driverVersion,omitempty"`
}

// NICInfo is one fabric-relevant network interface. It mirrors the vendor-
// neutral classification a node probe produces (management vs fabric, RDMA
// device, link layer) without importing any external inventory package.
type NICInfo struct {
	Name       string `json:"name"`
	Role       string `json:"role,omitempty"`       // management|fabric|other
	PCIVendor  string `json:"pciVendor,omitempty"`  // 0x15b3, ...
	Model      string `json:"model,omitempty"`      // "ConnectX-7"
	RDMADevice string `json:"rdmaDevice,omitempty"` // "mlx5_0"
	LinkLayer  string `json:"linkLayer,omitempty"`  // ethernet|infiniband
	SpeedMbps  int32  `json:"speedMbps,omitempty"`
	MTU        int32  `json:"mtu,omitempty"`
}

// PCIObservation is a fingerprint-probe's count of accelerators and RDMA
// adapters, as read from the PCI bus. A nil count means the probe could not
// measure it (acceleratorCount=n/a, for instance), never zero.
type PCIObservation struct {
	AcceleratorCount *int32 `json:"acceleratorCount,omitempty"`
	HCACount         *int32 `json:"hcaCount,omitempty"`
	// ObservedAt is when the probe's result was recorded.
	ObservedAt metav1.Time `json:"observedAt,omitempty"`
}

// NodeFingerprintStatus is the captured identity — the baseline a burn-in
// verdict is bound to, and the drift detector between runs.
type NodeFingerprintStatus struct {
	// CapturedAt is when this identity was last OBSERVED TO CHANGE, not when it
	// was last looked at. A field that moved on every reconcile would make
	// every node's fingerprint churn on every node heartbeat, and would say
	// nothing.
	CapturedAt *metav1.Time `json:"capturedAt,omitempty"`
	GPUs       []GPUInfo    `json:"gpus,omitempty"`
	NICs       []NICInfo    `json:"nics,omitempty"`

	// PCI is what the last fingerprint-probe run on this node counted on the PCI
	// bus. It is NOT part of the digest: it is evidence recorded by a run, not
	// identity observed from the Node object, and it is preserved across
	// reconciles.
	PCI     *PCIObservation `json:"pci,omitempty"`
	OSImage string          `json:"osImage,omitempty"`
	Kernel  string          `json:"kernel,omitempty"`

	// Labels is the HARDWARE-IDENTITY subset of the node's labels, not a copy
	// of all of them. Copying every label would fold scheduling state, taints,
	// topology and — worst — the burn-in verdict labels this operator's own
	// consumers write onto nodes into the digest, so the operator would report
	// hardware drift in response to its own writes.
	Labels map[string]string `json:"labels,omitempty"`
	// Digest is a stable hash of the salient hardware identity; a change between
	// runs means the hardware under a prior verdict is no longer the same.
	//
	// It is written as "<scheme>:<hex>". The scheme prefix exists so that a
	// change to WHAT the operator considers salient is distinguishable from a
	// change to the hardware itself: digests of different schemes are not
	// comparable, and an incomparable pair is never reported as drift.
	Digest             string `json:"digest,omitempty"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`

	// HardwareDigest and SoftwareDigest are Digest split in two (#732).
	// HardwareDigest covers the labels, GPUs and NICs; SoftwareDigest covers the
	// OS image and kernel. A change in the hardware one means the node is a
	// different machine and its verdict is stale (ConditionNodeFingerprintVerdictStale);
	// a change in the software one alone is routine patching and sets
	// ConditionNodeFingerprintSoftwareDrifted until a later run passes. Digest
	// itself is unchanged, so the split moves no scheme version. Empty on a
	// fingerprint captured before the split: the first pass fills them without
	// any claim about change.
	// +optional
	HardwareDigest string `json:"hardwareDigest,omitempty"`
	// +optional
	SoftwareDigest string `json:"softwareDigest,omitempty"`

	// Inventory is what the node's own hardware reported about itself in the
	// latest finished fingerprint-probe result for it: BIOS, BMC, GPU VBIOS
	// and InfoROM, NIC and NVMe firmware, the BIOS settings the OS can read,
	// driver and CUDA versions, and identities as digests only (GPU UUIDs and
	// serials, system and board serials). Keyed by the metric name the runner
	// emitted; "n/a" where the runner declared it could not read one.
	//
	// It is NOT part of Digest. A component that changes between two
	// fingerprint-probe results, with both values known, sets Drifted with
	// reason InventoryChanged; a component that becomes unreadable, or is seen
	// for the first time, is not drift. Keeping it out of the digest means the
	// first ingestion on every node is not reported as a fleet-wide change and
	// the digest scheme need not move.
	// +optional
	Inventory map[string]string `json:"inventory,omitempty"`
	// InventorySource names the result Inventory was read from.
	// +optional
	InventorySource *InventorySource `json:"inventorySource,omitempty"`

	// Conditions carries the drift signal; see ConditionNodeFingerprintDrifted.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// AcceleratorModes is the node's accelerator mode as the runners last
	// MEASURED it: MIG, CC and virtualisation from host-health, AMD partitions
	// from host-health or fingerprint-probe. A run reads it at start and
	// refuses a node in a mode its profile did not declare.
	//
	// NOT part of Digest. A mode change is a change in what a verdict
	// describes and arguably belongs in it, but folding a new field in changes
	// the digest scheme, which is a decision taken once, deliberately, and not
	// as a side effect of recording a field.
	// +optional
	AcceleratorModes *ObservedAcceleratorModes `json:"acceleratorModes,omitempty"`
}

// ObservedAcceleratorModes is what the runners reported about a node's
// accelerator modes. A field is empty where no runner reported it — the mode
// is unknown, not the default. A node whose devices disagree records every
// distinct value joined by "+" ("disabled+enabled").
type ObservedAcceleratorModes struct {
	MIG              string `json:"mig,omitempty"`
	CC               string `json:"cc,omitempty"`
	Virtualization   string `json:"virtualization,omitempty"`
	ComputePartition string `json:"computePartition,omitempty"`
	MemoryPartition  string `json:"memoryPartition,omitempty"`
	// Sources names the results the modes were read from, as
	// "<namespace>/<run>/<test>".
	Sources []string `json:"sources,omitempty"`
	// ObservedAt is when the newest of those results finished.
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
}

// Drift signalling.
//
// A burn-in verdict is a statement about a specific machine at a specific
// moment. The fingerprint is what binds the two: it records the hardware the
// verdict describes, so that "spark-a passed" can later be checked against
// "spark-a is still the machine that passed".
//
// The constants below are the vocabulary of that check. They live in the API
// package rather than in the controller because an external consumer — the
// thing that decides whether to trust an old verdict — has to match on them,
// and a constant only the controller knows is a constant no consumer can rely
// on and no test can prove the controller honours.
const (
	// ConditionNodeFingerprintDrifted is True when the node's salient hardware
	// identity has changed since the fingerprint was first captured.
	//
	// It is deliberately STICKY: it is not cleared when a later reconcile finds
	// the digest stable again. It has to be, because the fingerprint is updated
	// to describe the node as it is now — so one pass after the change, the new
	// state IS the baseline and a self-clearing condition would erase the only
	// record that anything happened, usually within seconds and always before a
	// human saw it. The condition's LastTransitionTime is when the node FIRST
	// drifted, its message is the most recent change, and the accompanying
	// Events carry the history.
	//
	// Clearing it is an act of judgement, not of bookkeeping: whoever
	// re-establishes the baseline (typically by re-running acceptance and
	// deleting the NodeFingerprint so it is recaptured) is asserting that the
	// node is trustworthy again. The operator does not make that assertion on
	// its own, and it does not launch runs on drift — that is future policy.
	ConditionNodeFingerprintDrifted = "Drifted"

	// ConditionNodeFingerprintVerdictStale is True from a meaningful hardware
	// change (hardware digest, or a firmware/swap/count/setting/identity change
	// in the inventory) until a later BurnInRun covering the node passes. It says
	// every verdict recorded for the node before the change describes other
	// hardware. A node in this state also carries the label LabelRequalifyKey(), which
	// is the selector an external scheduler uses to queue a re-qualification run.
	ConditionNodeFingerprintVerdictStale = "VerdictStale"
	ReasonVerdictStaleHardwareChanged    = "HardwareChanged"

	// ConditionNodeFingerprintSoftwareDrifted is True when only the OS image or
	// kernel changed. It is recorded, never sticky, and clears on the next
	// passing BurnInRun that covers the node. It does not make the verdict stale.
	ConditionNodeFingerprintSoftwareDrifted = "SoftwareDrifted"
	ReasonSoftwareChanged                   = "SoftwareChanged"

	// ReasonFingerprintBaselineCaptured marks the first capture for a node.
	// There is nothing to compare against yet, so this is not evidence that the
	// hardware is unchanged — only that a baseline now exists.
	ReasonFingerprintBaselineCaptured = "BaselineCaptured"

	// ReasonFingerprintStarting marks a newly joined node whose observed GPU
	// count is still below its expected inventory within the startup grace
	// bound while GPU software initializes. It is not drift.
	ReasonFingerprintStarting = "Starting"

	// ReasonFingerprintIncompleteInventory means the node's startup grace bound
	// elapsed while its observed GPU count remained below its expected
	// inventory. It sets Drifted=True and emits a single HardwareDrift warning.
	ReasonFingerprintIncompleteInventory = "IncompleteInventory"

	// ReasonFingerprintStable means the recomputed digest matches the stored
	// one: the salient identity is unchanged since the baseline.
	ReasonFingerprintStable = "DigestStable"

	// ReasonFingerprintDigestChanged means the recomputed digest differs from
	// the stored one under the SAME scheme — a real change in the hardware
	// identity, and the only reason that sets the condition True.
	ReasonFingerprintDigestChanged = "DigestChanged"

	// ReasonFingerprintSchemeChanged means the stored digest was produced by a
	// different digest scheme. The two hashes are not comparable, so the
	// operator re-baselines and says nothing about the hardware. Reporting an
	// operator upgrade as a fleet-wide hardware change would be a false alarm
	// on every node at once, which is how a drift signal stops being read.
	ReasonFingerprintSchemeChanged = "DigestSchemeChanged"

	// ConditionNodeFingerprintAcceleratorCountMismatch is True when the probe's
	// PCI accelerator count disagrees with the accelerators the node advertises
	// in status.allocatable (nvidia.com/gpu, amd.com/gpu). A device plugin that
	// never came up or lost a card is the usual cause. Unlike Drifted it
	// follows the evidence and clears when the counts agree again.
	ConditionNodeFingerprintAcceleratorCountMismatch = "AcceleratorCountMismatch"

	// ReasonFingerprintInventoryChanged: a firmware, BIOS-setting or device
	// identity component of Inventory changed between two fingerprint-probe
	// results, with both values known. A firmware update, a reflashed card or
	// a swapped GPU: the verdicts recorded before it describe other firmware.
	ReasonFingerprintInventoryChanged = "InventoryChanged"

	// EventReasonHardwareDrift is the Event reason emitted alongside a
	// transition to Drifted=True.
	EventReasonHardwareDrift = "HardwareDrift"
)

// LabelRequalifyKey is set to "true" on a NodeFingerprint while its
// VerdictStale condition is True, and removed when it clears.
func LabelRequalifyKey() string { return identity.Key("requalify") }

// LabelExpectedGPUCountKey is a node label carrying the node's expected GPU
// count from hardware inventory. While a newly joined node reports fewer GPUs
// than this within the startup grace bound, its fingerprint reports Starting
// rather than HardwareDrift.
func LabelExpectedGPUCountKey() string { return identity.Key("expected-gpu-count") }

// LabelRequalify is LabelRequalifyKey() under the default label domain.
//
// Deprecated: use LabelRequalifyKey(); correct only for the default label domain.
const LabelRequalify = "burnin.glimmer.ai/requalify"

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=nfp,categories=burnin
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="Digest",type=string,JSONPath=`.status.digest`

// NodeFingerprint is the captured hardware/network identity of a node.
type NodeFingerprint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NodeFingerprintSpec   `json:"spec,omitempty"`
	Status            NodeFingerprintStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NodeFingerprintList contains a list of NodeFingerprint.
type NodeFingerprintList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeFingerprint `json:"items"`
}

// InventorySource identifies the BurnInRun result an Inventory came from.
type InventorySource struct {
	// Run is the BurnInRun, as namespace/name.
	Run string `json:"run"`
	// Test is the result's test name within the run.
	Test string `json:"test"`
	// FinishedAt is when that result finished.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}
