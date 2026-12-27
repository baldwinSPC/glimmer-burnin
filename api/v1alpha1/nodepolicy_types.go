package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// Node policy: what a run checks before it takes a node, what it does about the
// workload already on that node, and what it leaves behind when the node fails.
//
// Pre-flight is opt-in. The other two have SAFE defaults, and both are
// behaviour changes from the versions before them: an omitted drain is Refuse
// (a node with a device-holding pod on it is not loaded), and an omitted
// failure policy is KeepCordoned (a node that failed stays out of service until
// `burnin release`). A field the apiserver never defaulted — an object written
// before the field existed — reads exactly like the default, because each is a
// pointer whose nil is resolved by EffectiveMode / EffectiveAction.

// ─── Pre-flight ───────────────────────────────────────────────────────────────

// PreflightCheck names one check spec.preflight runs before the run holds
// anything.
// +kubebuilder:validation:Enum=NodeExists;NodeReady;HostnameLabel;NotHeld;DevicesAllocatable;FabricPrerequisites;DeviceCount;ImagesResolve
type PreflightCheck string

const (
	// PreflightNodeExists: every target names a Node the apiserver has. A typo
	// used to cost the pod's scheduling grace period and end as an Error.
	PreflightNodeExists PreflightCheck = "NodeExists"
	// PreflightNodeReady: every target's NodeReady condition is True.
	PreflightNodeReady PreflightCheck = "NodeReady"
	// PreflightHostnameLabel: every target's kubernetes.io/hostname label equals
	// its name. Runner pods select on that label, so a node whose label differs
	// would never receive one.
	PreflightHostnameLabel PreflightCheck = "HostnameLabel"
	// PreflightNotHeld: no target is held out of service by an earlier run's
	// failure policy (AnnotationFailureHoldKey()). That node is waiting for a human;
	// running on it again would either be blocked by its taint or overwrite the
	// record of why it was taken out.
	PreflightNotHeld PreflightCheck = "NotHeld"
	// PreflightDevicesAllocatable: every extended resource (a device, named
	// <domain>/<name>) a test's runner requests is allocatable on every target
	// in at least the requested quantity. A pod asking for more devices than the
	// node advertises is never scheduled. The fabric resources of a Pair- or
	// Group-scope test are PreflightFabricPrerequisites' business instead, so
	// each missing resource is reported by exactly one check.
	PreflightDevicesAllocatable PreflightCheck = "DevicesAllocatable"
	// PreflightFabricPrerequisites: every NON-accelerator extended resource a
	// Pair- or Group-scope test requests — an RDMA device, a NIC virtual
	// function — is allocatable on every target. A fabric test has to land on
	// every node of its pair or group, so one node missing its RDMA resource
	// leaves the whole collective unschedulable. Locked-memory limits are a
	// container-runtime setting the apiserver cannot see and are not checked.
	PreflightFabricPrerequisites PreflightCheck = "FabricPrerequisites"
	// PreflightDeviceCount: the number of accelerators each target can
	// allocate equals the number its NodeFingerprint records. Fewer means a
	// device fell off the bus or out of the device plugin since the node was
	// fingerprinted, and a run would measure — and certify — a smaller machine
	// than the one on record. A node with no fingerprint is not compared, and
	// the condition says so.
	PreflightDeviceCount PreflightCheck = "DeviceCount"
	// PreflightImagesResolve: the runner image of every planned test resolves
	// for every target's accelerator vendor, through the same ladder the pod
	// builder uses (pkg/runnerimages.Resolve). A test with no image for a
	// node's vendor otherwise fails only when its pod is built, after the node
	// was cordoned. Resolution only: it does not ask a registry whether the
	// image exists or carries the node's architecture.
	PreflightImagesResolve PreflightCheck = "ImagesResolve"
)

// PreflightOccupancyCheck is the name the drain policy's occupancy check
// reports under. It is not a PreflightCheck — spec.preflight.skip cannot name
// it — because it runs whenever drain mode is Refuse, whether or not
// spec.preflight is set.
const PreflightOccupancyCheck = "NodeOccupied"

// Every pre-flight check that ran is recorded as its OWN condition on the run,
// of type PreflightConditionType(check) — PreflightNodeReady,
// PreflightNodeOccupied, … — True when it passed on every target it read and
// False, with every failing node in its message, when it did not. A target with
// no Node is read by NodeExists alone; every other check names it in its
// message, and a check that read no target at all is Unknown, never True. A
// check that did not run has no condition. Admitted carries only the decision.
const (
	// PreflightConditionPrefix prefixes the check's name to form its
	// condition type.
	PreflightConditionPrefix = "Preflight"
	// ReasonPreflightCheckPassed: the check passed on every target.
	ReasonPreflightCheckPassed = "CheckPassed"
	// ReasonPreflightCheckFailed: the check failed on at least one target.
	ReasonPreflightCheckFailed = "CheckFailed"
	// ReasonPreflightNoTargetRead: the check found no fault but read no target,
	// because no target has a Node, so it has nothing to say it passed on. The
	// condition is Unknown.
	ReasonPreflightNoTargetRead = "NoTargetRead"
)

// PreflightConditionType is the condition type a pre-flight check is recorded
// under.
func PreflightConditionType(check string) string {
	return PreflightConditionPrefix + check
}

// AllPreflightChecks is every check spec.preflight runs unless skipped.
var AllPreflightChecks = []PreflightCheck{
	PreflightNodeExists,
	PreflightNodeReady,
	PreflightHostnameLabel,
	PreflightNotHeld,
	PreflightDevicesAllocatable,
	PreflightFabricPrerequisites,
	PreflightDeviceCount,
	PreflightImagesResolve,
}

// PreflightSpec turns on the checks a run makes against its targets before it
// cordons anything. Setting it at all (`preflight: {}`) enables every check in
// AllPreflightChecks; Skip removes named ones.
//
// A failing check REFUSES the run exactly as admission does: terminal Error,
// Admitted=False with reason PreflightFailed, a False Preflight<Check>
// condition per failing check, a synthetic admission result naming every
// failing (node, check), and nothing held — no finalizer, no cordon, no pod. A
// refusal costs the fleet nothing to undo.
//
// The occupancy check is not listed here because it belongs to the drain
// policy: spec.target.drain.mode Refuse runs it whether or not preflight is set.
type PreflightSpec struct {
	// Skip names checks not to run.
	// +optional
	Skip []PreflightCheck `json:"skip,omitempty"`
}

// Skips reports whether this spec names a check in Skip. A nil spec skips
// nothing: it asks for no check, which is not the same as refusing one.
func (p *PreflightSpec) Skips(c PreflightCheck) bool {
	if p == nil {
		return false
	}
	for _, s := range p.Skip {
		if s == c {
			return true
		}
	}
	return false
}

// Enabled reports whether a check is to be run under this spec.
func (p *PreflightSpec) Enabled(c PreflightCheck) bool {
	return p != nil && !p.Skips(c)
}

// Admission reasons the node policy adds to ConditionRunAdmitted.
const (
	// ReasonPreflightFailed: refused, because at least one pre-flight check
	// (spec.preflight, or the occupancy check of drain mode Refuse) failed on a
	// target. The message names the failing checks; each one's
	// Preflight<Check> condition names the failing nodes.
	ReasonPreflightFailed = "PreflightFailed"
)

// ─── Drain ────────────────────────────────────────────────────────────────────

// DrainMode decides what a run does about workload already on a node it is
// about to load.
// +kubebuilder:validation:Enum=None;Refuse;Evict
type DrainMode string

const (
	// DrainNone leaves other pods where they are. The burn-in runs beside them.
	// The behaviour before the drain policy existed; now opt-in.
	DrainNone DrainMode = "None"
	// DrainRefuse does not run on a node that has a selected pod on it — the
	// DEFAULT, because a burn-in beside a tenant both starves the tenant and
	// measures the contention instead of the hardware: the run
	// is refused at pre-flight, and a wave that finds one later (it landed
	// after admission) closes its attempt as an Error naming the pods.
	DrainRefuse DrainMode = "Refuse"
	// DrainEvict evicts the selected pods through the Eviction API once the node
	// is cordoned and before the runner pod is created, and waits for them to
	// go. A PodDisruptionBudget that forbids an eviction is honoured — the
	// apiserver refuses it and the run asks again on its next pass — until
	// TimeoutSeconds, when the attempt closes as an Error and the node is given
	// back.
	DrainEvict DrainMode = "Evict"
)

// DefaultDrainTimeoutSeconds bounds a drain when spec.target.drain sets none.
const DefaultDrainTimeoutSeconds = 600

// DrainSpec is spec.target.drain.
type DrainSpec struct {
	// Mode is Refuse (default), Evict or None.
	// +kubebuilder:default=Refuse
	// +optional
	Mode DrainMode `json:"mode,omitempty"`

	// TimeoutSeconds bounds how long an Evict drain waits for the selected pods
	// to leave a node, counted from its first eviction on that node. Default
	// 600. On expiry the attempt is an Error — the hardware was not judged —
	// and retry budget applies to it like any other Error.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`

	// IgnoreDaemonSets leaves pods owned by a DaemonSet alone. Default true: a
	// DaemonSet pod tolerates the cordon and is recreated as soon as it is
	// evicted, so evicting it achieves nothing. False counts them as occupants
	// (Refuse) or evicts them (Evict).
	// +optional
	IgnoreDaemonSets *bool `json:"ignoreDaemonSets,omitempty"`

	// PodSelector selects which pods on the node are occupants. When unset, an
	// occupant is a pod holding a DEVICE — any container requesting or limiting
	// an extended resource (`<domain>/<name>`, outside kubernetes.io) — because
	// that is the workload that contends with a burn-in for the hardware under
	// test. An empty selector (`{}`) selects every pod; a non-empty one selects
	// exactly the pods it matches.
	//
	// Never selected, whatever this says: mirror (static) pods, pods that have
	// terminated, and this operator's own runner pods.
	// +optional
	PodSelector *metav1.LabelSelector `json:"podSelector,omitempty"`
}

// EffectiveMode is the mode with the default applied.
func (d *DrainSpec) EffectiveMode() DrainMode {
	if d == nil || d.Mode == "" {
		return DrainRefuse
	}
	return d.Mode
}

// ─── Failure policy ───────────────────────────────────────────────────────────

// FailureAction is what a Failed run does with the nodes it failed.
// +kubebuilder:validation:Enum=Release;KeepCordoned;Taint
type FailureAction string

const (
	// FailureRelease restores every node's prior schedulability, as for any
	// other verdict. The behaviour before the failure policy existed; now
	// opt-in.
	FailureRelease FailureAction = "Release"
	// FailureKeepCordoned leaves each failed node unschedulable and records a
	// failure hold on it (AnnotationFailureHoldKey()) for a human to clear. The
	// DEFAULT: a node that failed acceptance must not go back to the scheduler
	// on the strength of nobody having acted yet.
	FailureKeepCordoned FailureAction = "KeepCordoned"
	// FailureTaint restores the node's prior schedulability but adds a taint
	// (spec.onFailure.taint) and records the failure hold. Use it where a
	// cordon is someone else's tool and a taint is the fleet's way to say
	// "not for general workload".
	FailureTaint FailureAction = "Taint"
)

// FailureTaintKey is the taint key FailureTaint uses when none is set.
func FailureTaintKey() string { return identity.Key("failed") }

// DefaultFailureTaintKey is FailureTaintKey() under the default label domain.
//
// Deprecated: use FailureTaintKey(); correct only for the default label domain.
const DefaultFailureTaintKey = "burnin.glimmer.ai/failed"

// FailureTaintSpec is the taint spec.onFailure.taint adds.
type FailureTaintSpec struct {
	// Key of the taint. Default burnin.glimmer.ai/failed.
	// +optional
	Key string `json:"key,omitempty"`
	// Effect of the taint. Default NoSchedule.
	// +kubebuilder:validation:Enum=NoSchedule;PreferNoSchedule;NoExecute
	// +optional
	Effect corev1.TaintEffect `json:"effect,omitempty"`
}

// FailurePolicy is spec.onFailure: what a run that settles FAILED does with
// the nodes whose results failed.
//
// It applies to Failed only. An Error says the machinery broke and the
// hardware was never judged, so it is no reason to keep a node out of service;
// Passed, Error and Cancelled runs always release. Only the nodes a Failed
// result names are held — a node that passed in the same run goes back.
//
// A held node carries AnnotationFailureHoldKey(), and no cordon stamp, so the
// orphaned-cordon reaper leaves it alone and no later run treats it as its
// own. It is released by a human: `burnin release <node>`, or by setting
// AnnotationReleaseHold on the node, which the operator acts on — restoring
// the schedulability the run found, removing the taint and label it added,
// and removing both annotations.
type FailurePolicy struct {
	// Action is KeepCordoned (default), Taint or Release.
	// +kubebuilder:default=KeepCordoned
	// +optional
	Action FailureAction `json:"action,omitempty"`

	// Taint is the taint the Taint action adds. Ignored by other actions.
	// +optional
	Taint *FailureTaintSpec `json:"taint,omitempty"`

	// Label, when set, is a label KEY written on every held node with the value
	// "Failed", for a selector to find held nodes by. Removed on release.
	// +kubebuilder:validation:MaxLength=317
	// +optional
	Label string `json:"label,omitempty"`
}

// EffectiveAction is the action with the default, KeepCordoned, applied.
func (f *FailurePolicy) EffectiveAction() FailureAction {
	if f == nil || f.Action == "" {
		return FailureKeepCordoned
	}
	return f.Action
}

const ()

// AnnotationFailureHoldKey is written on a NODE that a Failed run kept out of
// service under spec.onFailure. Its value is JSON (FailureHoldRecord): the
// run, the action, what the node's schedulability was before the run, and
// the taint and label added — everything the release needs to undo exactly
// what the hold did and nothing else.
func AnnotationFailureHoldKey() string { return identity.Key("failure-hold") }

// AnnotationFailureHold is AnnotationFailureHoldKey() under the default label domain.
//
// Deprecated: use AnnotationFailureHoldKey(); correct only for the default label domain.
const AnnotationFailureHold = "burnin.glimmer.ai/failure-hold"

// AnnotationReleaseHoldKey is set on a NODE by a human (or `burnin release`) to
// clear a failure hold. Any non-empty value. The operator removes it along
// with the hold.
func AnnotationReleaseHoldKey() string { return identity.Key("release-hold") }

// AnnotationReleaseHold is AnnotationReleaseHoldKey() under the default label domain.
//
// Deprecated: use AnnotationReleaseHoldKey(); correct only for the default label domain.
const AnnotationReleaseHold = "burnin.glimmer.ai/release-hold"

// AnnotationHoldReleasedKey is written on a NODE by the operator when it clears
// a failure hold, in the same update. Its value is the Run of the hold it
// cleared ("<namespace>/<name>/<uid>"). It is the durable record that a human
// released that run's hold, so a later pass of the same run (a retried
// cleanup, or one working from a stale view of the run) does not place the
// hold again and silently undo the release. The value is a comma-separated
// list of runs, oldest first, so a later release adds to it. It holds at most
// 16 entries (the oldest is dropped) and an entry whose run no longer exists
// is pruned.
func AnnotationHoldReleasedKey() string { return identity.Key("hold-released") }

// FailureHoldRecord is the value of AnnotationFailureHoldKey().
type FailureHoldRecord struct {
	// Run is "<namespace>/<name>/<uid>" of the run that held the node.
	Run string `json:"run"`
	// Action is KeepCordoned or Taint.
	Action FailureAction `json:"action"`
	// PriorUnschedulable is the node's schedulability as the run found it, which
	// is what a release restores.
	PriorUnschedulable bool `json:"priorUnschedulable"`
	// TaintKey and TaintEffect name the taint the hold added, if any.
	TaintKey    string             `json:"taintKey,omitempty"`
	TaintEffect corev1.TaintEffect `json:"taintEffect,omitempty"`
	// Label is the label key the hold added, if any.
	Label string `json:"label,omitempty"`
}
