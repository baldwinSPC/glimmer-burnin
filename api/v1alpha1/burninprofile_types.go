package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BurnInProfileSpec is an ordered acceptance suite: which tests, in what order,
// and the overall verdict policy. A profile is what an operator "runs" against
// hardware ("acceptance", "quick-smoke", "pair-network").
type BurnInProfileSpec struct {
	// Tests are executed in order. Each references a BurnInTest by name (same
	// namespace) or inlines a spec.
	//
	// The ceiling is generous (an acceptance suite is a dozen entries) and
	// exists so the apiserver can bound the cost of the per-entry rules below.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	Tests []ProfileTest `json:"tests"`

	// FailFast stops the run at the first failing test (default false — a full
	// acceptance sweep usually wants every result even after one failure).
	FailFast bool `json:"failFast,omitempty"`

	// MinimumEvidence is how many REQUIRED test executions must settle Passed
	// on EACH target node before the run may be Passed (default 1).
	//
	// A skipped test is neither a failure nor a pass, so without a floor a run
	// whose every required test skipped on a node — or a profile with no
	// required tests at all — would settle Passed having measured nothing
	// there. A run that has no required failure or error but falls short of
	// this floor on any node settles Error, with condition EvidenceSufficient
	// False, reason NoEvidence, and the short nodes named. Optional tests never
	// count towards it. Raise it to demand more than one required pass per
	// node; it cannot be lowered below one.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MinimumEvidence *int32 `json:"minimumEvidence,omitempty"`

	// Sinks names BurnInSinks (same namespace) that results are exported to.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	Sinks []string `json:"sinks,omitempty"`

	// FaultWatch watches every target node for the WHOLE run, not one test's
	// window: kernel log (Xid, AER, MCE, EDAC, amdgpu RAS), PCIe AER counters,
	// NIC and InfiniBand link state, and GPU error counters. Each fault is
	// recorded with the time it happened and attributed to the test that was
	// running on that node at that moment.
	//
	// Unset (the default) runs no watcher. When set, the operator starts one
	// watcher pod per node as the run first puts work on it, reads it when the
	// run ends, and records one result per node named "fault-watch" (a name
	// the profile's own tests may then not use). The watcher is a host-health
	// runner in its run-scoped mode, so the spec's thresholds are written in
	// host-health's metric names (xidEvents, eccErrors, pcieReplayErrors, ...)
	// and judged over the whole run.
	// +optional
	FaultWatch *FaultWatchSpec `json:"faultWatch,omitempty"`

	// NodeAgent reads every test's node-telemetry window from the node agent
	// (`burnin agent`, docs/node-agent.md), so the node* metrics reach the
	// verdict in a cluster the way they do under `burnin run`.
	//
	// Unset (the default) changes nothing, and a threshold on a node* metric
	// fails closed because nothing reports one. When set, each runner pod gets
	// a native sidecar from Image that opens a window on the agent's socket as
	// the pod starts and closes it once the runner exits. An agent that is
	// absent or unreachable merges NO node* metric (omitted, never zero), so
	// such a gate still fails closed. The sidecar runs as uid 65532 with
	// socketGroup as its group, mounts only SocketDir, read-only, and holds no
	// privilege. Only a host-health runner is also given SocketDir, read-only,
	// and the group, and its pod starts only once the agent's socket exists.
	// +optional
	NodeAgent *NodeAgentSpec `json:"nodeAgent,omitempty"`

	// Order is how a run walks this profile across its targets: TestMajor
	// (the default: each test finishes everywhere before the next starts) or
	// NodeMajor (each node runs the whole profile before its slot goes to the
	// next target). A BurnInRun may override it with its own spec.order.
	// +optional
	Order ExecutionOrder `json:"order,omitempty"`

	// ManifestRef names a ConfigMap (same namespace) holding the expected
	// inventory: per inventory metric (biosVersion, gpuVbiosVersions,
	// nvmeFirmwareRevisions, ...) the set of allowed values, as JSON in the
	// pkg/verdict.Manifest shape. It is read once, when the run starts, and
	// pinned with the plan; every result is then compared with it at verdict
	// time, deriving <metric>Conformant and manifestNonConformant for the
	// profile's thresholds to gate. A missing ConfigMap or key, or a manifest
	// that does not parse, refuses the run as a config Error.
	// +optional
	ManifestRef *ManifestRef `json:"manifestRef,omitempty"`

	// AcceleratorModes declares the accelerator modes this profile certifies
	// in. MIG, vGPU, confidential computing and AMD compute/memory partitions
	// change what every runner measures without changing the part, so a node
	// recorded in a mode not accepted here is REFUSED at start — the run is an
	// Error naming the node and mode, never a pass and never a skip.
	//
	// Unset, or an unset field, accepts only the whole-device mode: MIG
	// disabled, CC off, no virtualisation or pass-through, SPX, NPS1. The
	// policy also reaches every host-health test as BURNIN_ACCELERATOR_MODES,
	// so the runner judges against the same declaration.
	// +optional
	AcceleratorModes *AcceleratorModePolicy `json:"acceleratorModes,omitempty"`
}

// FaultWatchSpec is the run-scoped watcher a profile asks for. It names a
// BurnInTest of kind host-health (or custom, for an image that speaks the same
// contract): the watcher is a host-health pod in every respect — image,
// hostPaths, privilege, thresholds — except that it runs until the run ends
// rather than for its own duration.
//
// There is deliberately no inline form. Embedding a whole BurnInTestSpec here
// would copy that schema into the BurnInProfile CRD a second time and push it
// past the client-side-apply size limit; a referenced BurnInTest is also the
// one object an operator reviews and pins, exactly like a profile's tests.
type FaultWatchSpec struct {
	// TestRef names an existing BurnInTest of kind host-health.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	TestRef string `json:"testRef"`
	// Required marks whether the watch's verdict counts towards the run's
	// (default true), exactly as ProfileTest.required does. A watch that could
	// not cover the run is an Error, and with required it leaves the run
	// unjudged rather than passing it.
	// +kubebuilder:default=true
	Required *bool `json:"required,omitempty"`
}

// NodeAgentSpec says how runner pods reach the node agent's socket.
type NodeAgentSpec struct {
	// Image runs the window sidecar (`burnin agent window`). It must carry
	// /burnin: the operator's own image does, at the same tag the agent's
	// DaemonSet runs.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Image string `json:"image"`
	// SocketDir is the host directory holding the agent's socket, agent.sock
	// (default /run/glimmer-burnin, where the shipped DaemonSet and systemd
	// unit put it).
	// +kubebuilder:default="/run/glimmer-burnin"
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^/`
	// +optional
	SocketDir string `json:"socketDir,omitempty"`
	// SocketGroup is the group the agent hands its socket to (its
	// --socket-gid). The socket is mode 0660, so the sidecar runs with this
	// as its group and with no other grant. The default is the group the
	// shipped DaemonSet and the chart's nodeAgent.socketGroup use.
	// +kubebuilder:default=2001
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2147483647
	// +optional
	SocketGroup int64 `json:"socketGroup,omitempty"`
}

// DefaultNodeAgentSocketGroup is NodeAgentSpec.SocketGroup's default, and the
// --socket-gid the shipped DaemonSet and the chart start the agent with.
// hack/chart holds the three to one value.
const DefaultNodeAgentSocketGroup int64 = 2001

// AcceleratorModePolicy lists, per mode dimension, the values a profile
// accepts. An empty list keeps that dimension's whole-device default; "any"
// accepts every value. The vocabulary is pkg/contract's
// AcceleratorModeDimensions.
type AcceleratorModePolicy struct {
	// MIG: enabled, disabled. A part with no MIG is judged as disabled.
	// +optional
	// +kubebuilder:validation:items:Enum=enabled;disabled;any
	MIG []string `json:"mig,omitempty"`
	// CC is NVIDIA confidential computing: on, off, devtools.
	// +optional
	// +kubebuilder:validation:items:Enum=on;off;devtools;any
	CC []string `json:"cc,omitempty"`
	// Virtualization: none, passthrough, vgpu, hostvgpu, hostvsga.
	// +optional
	// +kubebuilder:validation:items:Enum=none;passthrough;vgpu;hostvgpu;hostvsga;any
	Virtualization []string `json:"virtualization,omitempty"`
	// ComputePartition is the AMD compute partition: spx, dpx, tpx, qpx, cpx.
	// +optional
	// +kubebuilder:validation:items:Enum=spx;dpx;tpx;qpx;cpx;any
	ComputePartition []string `json:"computePartition,omitempty"`
	// MemoryPartition is the AMD memory partition (NPS): nps1, nps2, nps3,
	// nps4, nps6, nps8.
	// +optional
	// +kubebuilder:validation:items:Enum=nps1;nps2;nps3;nps4;nps6;nps8;any
	MemoryPartition []string `json:"memoryPartition,omitempty"`
}

// ManifestRef locates a manifest in a ConfigMap.
type ManifestRef struct {
	// Name is the ConfigMap's name, in the profile's namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Key is the data key holding the manifest JSON. Ignored when PerModel is
	// set.
	// +kubebuilder:default=manifest.json
	// +optional
	Key string `json:"key,omitempty"`
	// PerModel makes every key of the ConfigMap one model's manifest. A result
	// is compared with the manifest of the node's accelerator model as the
	// hardware catalog names it (fingerprint-probe's acceleratorModels), the
	// key being that name with every character outside [-._a-zA-Z0-9]
	// replaced by '-' ("NVIDIA H100 SXM5 80GB" -> "NVIDIA-H100-SXM5-80GB").
	// The key "default" serves a model with no key of its own and a node with
	// no catalogued accelerator. A node holding two models, or a model with
	// neither its own key nor a default, derives no conformance at all, so
	// its conformance gates fail closed and manifestDetail says why.
	// +optional
	PerModel bool `json:"perModel,omitempty"`
}

// ManifestDefaultModelKey is the per-model manifest key used when the node's
// model has none of its own.
const ManifestDefaultModelKey = "default"

// ManifestKeyDefault is the data key read when ManifestRef.Key is empty.
const ManifestKeyDefault = "manifest.json"

// ProfileTest references a BurnInTest or inlines one.
//
// Exactly one of the two is refused by the apiserver as well as by the
// reconciler: before the rule existed, a profile naming both (or neither) was
// accepted and every run of it ended as a terminal configuration Error, which
// told the author nothing until a run had already been created against it.
// +kubebuilder:validation:XValidation:rule="(has(self.testRef) && size(self.testRef) > 0) != has(self.inline)",message="exactly one of testRef or inline must be set"
type ProfileTest struct {
	// TestRef names an existing BurnInTest.
	// +kubebuilder:validation:MaxLength=253
	TestRef string `json:"testRef,omitempty"`
	// Inline defines the test directly (mutually exclusive with TestRef).
	Inline *BurnInTestSpec `json:"inline,omitempty"`
	// Required marks whether this test's failure fails the whole profile
	// (default true). Informational tests can be marked false.
	// +kubebuilder:default=true
	Required *bool `json:"required,omitempty"`

	// Variants expands this entry into one execution per cell of a matrix.
	//
	// compute-smoke runs an NVFP4 GEMM. That is one cell of a matrix the API
	// had no word for: the same kernel at FP8, BF16, TF32 and FP64 answers
	// different questions about the same silicon, and asking all five meant
	// authoring five BurnInTest objects differing by one environment variable,
	// each with its own name, its own thresholds, and its own copy of every
	// other field. The same shape recurs on every axis worth sweeping — message
	// size for a fabric test, buffer size for a bandwidth test, duration class
	// for a soak.
	//
	// Empty means one execution, exactly as before. A profile with no variants
	// plans identically to one written before variants existed.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Variants []TestVariant `json:"variants,omitempty"`

	// Stage names a mixed-load stage this entry belongs to. Entries sharing a
	// stage name run CONCURRENTLY on each node — say a GPU soak, a memory
	// stress, a fabric soak and a disk soak together — instead of one after
	// another, so the node is judged under the combined load it will carry in
	// service.
	//
	// The members of a stage must be adjacent in the profile, Node scope,
	// neither segmented (spec.soak) nor repeated, and there must be at least
	// two. They share one combined window: every member that honours a
	// duration is pinned to the longest member duration. Each member is still
	// judged on its own thresholds and keeps its own result;
	// status.stages records the folded verdict per node, and a stage whose
	// members never actually overlapped is an Error. Members of one stage must
	// be able to schedule side by side: their summed requests must fit every
	// target's allocatable, or the run is refused at start. A stage member is
	// never retried, since its retry would run alone.
	//
	// Empty means the entry runs on its own, exactly as before. Every cell of
	// a varied entry joins the entry's stage.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Stage string `json:"stage,omitempty"`
}

// TestVariant is one cell of a test's matrix.
//
// # Why a list and not a cartesian product
//
// A `matrix.axes` block that multiplied out was considered and rejected. It
// needs exclusion lists for the cells that make no sense, a cell-naming scheme,
// and per-cell thresholds anyway — at which point it has collapsed back into
// this list with extra machinery in front of it. Variants are the primitive;
// cartesian expansion can be layered on later as client-side sugar that emits
// them.
//
// # Why the controller never reads Axes
//
// Axes are OPAQUE labels. The controller injects them and echoes them and does
// not interpret them, ever. That is what keeps the vendor seam where it belongs:
// a precision, a message size or a duration class means something to a runner
// and nothing to a reconciler, and a controller that learned to branch on
// `precision: fp4` would be the `if nvidia {}` this project refuses, wearing a
// different hat.
type TestVariant struct {
	// Name suffixes the parent test's name and is this variant's RESULT
	// IDENTITY: the execution is planned as "<test>-<name>".
	//
	// Two variants of one test with the same name are refused at plan time by
	// the same unique-name check that refuses two tests with the same name,
	// because the failure is identical — the second would never run and its
	// verdict would silently overwrite the first's.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Axes describe what varies, as opaque labels: {precision: fp4},
	// {class: soak}, {messageBytes: "8"}.
	//
	// Each becomes BURNIN_VARIANT_<AXIS>=<value> in the runner's environment,
	// upper-cased, and is echoed onto the TestResult and into the delivery
	// envelope so a report can group a sweep's cells without parsing them back
	// out of names.
	// +optional
	Axes map[string]string `json:"axes,omitempty"`

	// The overlays. Nil INHERITS the parent test's value; non-nil REPLACES it.
	//
	// Thresholds replace rather than merge, and that is the one that matters.
	// An FP4 throughput floor is not an edited FP8 floor. Merging by metric name
	// would silently retain a gate the author believed they had replaced — and a
	// node failed against a threshold nobody can find in the profile is the
	// worst kind of verdict this project can produce, because there is nothing
	// to read that explains it.
	//
	// A variant that means to apply NO thresholds sets an empty (non-nil) list.
	// +optional
	DurationSeconds *int32 `json:"durationSeconds,omitempty"`
	// +optional
	Args []string `json:"args,omitempty"`
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`
	// +optional
	Thresholds []Threshold `json:"thresholds,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	RepeatCount *int32 `json:"repeatCount,omitempty"`
}

type BurnInProfileStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bip,categories=burnin
// +kubebuilder:printcolumn:name="FailFast",type=boolean,JSONPath=`.spec.failFast`
// +kubebuilder:printcolumn:name="MinEvidence",type=integer,JSONPath=`.spec.minimumEvidence`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BurnInProfile is an ordered acceptance suite of BurnInTests.
//
// There is no Tests column. One used to point an integer column at the tests
// LIST, which the apiserver cannot count and so rendered blank on every row; a
// count would need a status field, and nothing reconciles a profile to write
// one.
type BurnInProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInProfileSpec   `json:"spec,omitempty"`
	Status            BurnInProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInProfileList contains a list of BurnInProfile.
type BurnInProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInProfile `json:"items"`
}

// TargetSelector picks the node(s) a run targets.
type TargetSelector struct {
	// NodeNames explicitly names nodes. For a profile containing a Pair-scope
	// test exactly two are required, and they must be distinct; the operator
	// pairs them for the point-to-point tests, running the server on the first
	// and the client on the second. The requirement is ENFORCED at run start —
	// a Pair test against one node, or three, is a terminal configuration Error
	// naming the count it got, never a run that quietly measures something
	// else.
	//
	// Bounded by Kubernetes' documented per-cluster node limit; the bound is
	// what lets the apiserver price the run's immutability rule.
	// +kubebuilder:validation:MaxItems=5000
	// +kubebuilder:validation:items:MaxLength=253
	NodeNames []string `json:"nodeNames,omitempty"`
	// NodeSelector selects nodes by label (e.g. glimmer.ai/interconnect=roce-200g).
	// The same exactly-two rule applies to what it resolves to.
	// +kubebuilder:validation:MaxProperties=64
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// Rack selects every node whose rack label (the run's racks.topologyKey,
	// else the operator's --rack-topology-key, else
	// topology.kubernetes.io/zone) has this value. It is ANDed with
	// NodeSelector, so "the GPU nodes in rack r12" is both together. Ignored
	// when NodeNames is set.
	// +optional
	Rack string `json:"rack,omitempty"`
	// Tolerations applied to every test pod so it can land on tainted GPU nodes.
	// +kubebuilder:validation:MaxItems=64
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// Drain decides what the run does about pods already on a node before it
	// puts load there: refuse the node (default), evict them through the
	// Eviction API honouring PodDisruptionBudgets, or nothing. See DrainSpec.
	// +optional
	Drain *DrainSpec `json:"drain,omitempty"`
}
