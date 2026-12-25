package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// RunPhase is the lifecycle of a BurnInRun, and doubles as the phase of an
// individual TestResult.
// +kubebuilder:validation:Enum=Pending;Running;Passed;Failed;Error;Skipped;Cancelled
type RunPhase string

const (
	RunPending RunPhase = "Pending"
	RunRunning RunPhase = "Running"
	RunPassed  RunPhase = "Passed"
	RunFailed  RunPhase = "Failed"
	// RunError means the machinery malfunctioned (runner crash, unpullable
	// image): the hardware is unjudged. Distinct from Failed, which is a real
	// verdict about the hardware.
	RunError RunPhase = "Error"
	// RunSkipped (tests only) means the test does not apply to this hardware —
	// exit code 2 in the runner contract. A node that cannot run a test has
	// not failed it; collapsing Skip into Fail is the false-negative class
	// that made healthy Sparks look broken.
	RunSkipped RunPhase = "Skipped"
	// RunCancelled means a human or an external control plane stopped this run
	// on purpose (spec.cancel). It is terminal and it is NOT a verdict: the
	// hardware was not judged, and a cancelled run must never be reported or
	// summarised as Failed. It is kept distinct from Error for the opposite
	// reason — Error says our machinery broke, Cancelled says it did exactly
	// what it was told. A fleet operator has to be able to tell "I stopped
	// this" from "this stopped itself".
	RunCancelled RunPhase = "Cancelled"
)

// IsTerminal reports whether a phase is final — no further work will be done
// and the phase will not change again.
//
// It includes RunSkipped, which the run-scoped helper in the controller does
// not need to: a run never takes that phase, but a TestResult does, and a
// skipped test is finished. The two therefore agree on every phase a RUN can
// actually hold, and this one is additionally correct for a TestResult.
func (p RunPhase) IsTerminal() bool {
	switch p {
	case RunPassed, RunFailed, RunError, RunSkipped, RunCancelled:
		return true
	default:
		return false
	}
}

// Admission conditions.
//
// A refused run is terminal with phase Error, because Error is exactly what it
// means: the machinery declined to run, and the hardware was never judged. It
// deliberately does NOT get a phase of its own — a new terminal phase would have
// to be understood by every consumer of the delivery envelope before any of them
// could tell it from a pass, and a consumer that does not recognise a phase is a
// consumer that might treat it as one. The condition below is what makes the
// CAUSE machine-readable without moving the verdict.
const (
	// ConditionRunAdmitted says whether this run was allowed to take its
	// targets. False with reason TargetsBusy means another run already holds
	// one of them; the message names it, or says only that it is in another
	// namespace when it is.
	ConditionRunAdmitted = "Admitted"

	// ReasonRunAdmitted: the targets were free (or the run was forced).
	ReasonRunAdmitted = "TargetsAvailable"
	// ReasonRunForced: the targets were NOT free and spec.force admitted the
	// run anyway. Recorded separately from ReasonRunAdmitted so a verdict
	// produced under deliberate contention is identifiable as such.
	ReasonRunForced = "AdmittedByForce"
	// ReasonTargetsBusy: refused, because an already-active run holds a target.
	ReasonTargetsBusy = "TargetsBusy"
	// ReasonAcceleratorModeUndeclared: refused, because a target's
	// NodeFingerprint records an accelerator mode (MIG, CC, vGPU, an AMD
	// partition) the profile's spec.acceleratorModes does not accept. The
	// message names every such node and mode.
	ReasonAcceleratorModeUndeclared = "AcceleratorModeUndeclared"
	// ReasonEvictionNotGranted: refused, because spec.target.drain.mode is
	// Evict and this operator was installed without the permission to evict
	// (the chart's drain.allowEviction, which also sets --allow-eviction).
	// Refused before anything is held, rather than discovered as a Forbidden
	// on a node the run has already cordoned.
	ReasonEvictionNotGranted = "EvictionNotGranted"

	// ConditionAcceleratorModesVerified says whether every target's accelerator
	// mode was known when the run was admitted. False with reason
	// ModesNotRecorded lists the targets whose NodeFingerprint records no mode:
	// they were NOT refused — absence is not a declaration — but the plan-time
	// check said nothing about them, and only host-health, if the profile runs
	// it, checks them at all.
	ConditionAcceleratorModesVerified = "AcceleratorModesVerified"
	// ReasonModesAccepted: every target recorded modes the profile accepts.
	ReasonModesAccepted = "ModesAccepted"
	// ReasonModesNotRecorded: at least one target recorded no mode.
	ReasonModesNotRecorded = "ModesNotRecorded"
	// ReasonNotPermitted: refused, because the BurnInPolicy does not let this
	// run's namespace do what the run asks — target one of its nodes, exceed a
	// namespace ceiling, or set spec.force.
	ReasonNotPermitted = "NotPermittedByPolicy"
	// ReasonFacilityCeiling: refused, because admitting the run would take all
	// admitted runs together past a BurnInPolicy facility ceiling and the run
	// does not queue, or because it could never fit under one on its own. A
	// run with spec.admission Queue waits instead (reason Queued).
	ReasonFacilityCeiling = "FacilityCeilingReached"
)

const (
	// ConditionRunStuck is True when the run was ended because it outlived its
	// deadline without reaching a verdict. Absent otherwise: a condition that is
	// always present is one nobody reads. The phase is Error, never Failed.
	ConditionRunStuck = "Stuck"
	// ReasonDeadlineExceeded: the run outlived status.effectiveDeadlineSeconds.
	ReasonDeadlineExceeded = "DeadlineExceeded"

	// ConditionRunProgressing is True while the run is making progress, with
	// status.lastProgressTime saying when it last did.
	ConditionRunProgressing = "Progressing"
	ReasonProgressing       = "Progressing"
	// ConditionRunStalled is True while no progress has landed for the stall
	// window. It does not end the run, and it clears when progress resumes.
	ConditionRunStalled = "Stalled"
	ReasonNoProgress    = "NoProgress"
)

// AdmittedCeilings are the policy ceilings a run was admitted under. They are
// status, not spec, because they are the operator's decision rather than the
// run author's: whoever can edit the run's spec must not be able to widen
// them after admission.
type AdmittedCeilings struct {
	// MaxConcurrentNodes caps spec.maxConcurrentNodes for the run's whole
	// life. Lowering the spec still takes effect; raising it past this does not.
	// +optional
	MaxConcurrentNodes *int32 `json:"maxConcurrentNodes,omitempty"`
	// DeadlineSeconds caps spec.deadlineSeconds, and is the run's deadline
	// when the spec sets none.
	// +optional
	DeadlineSeconds *int32 `json:"deadlineSeconds,omitempty"`
}

// CancelPolicy decides what happens to work already in flight when a run is
// cancelled.
// +kubebuilder:validation:Enum=Graceful;Immediate
type CancelPolicy string

const (
	// CancelGraceful stops launching new work and lets the executions already
	// running finish, so their results and metrics are recorded. This is the
	// default because an in-flight burn-in is expensive evidence: a soak that
	// is four hours in has already cost the fleet those four hours, and
	// throwing the result away means paying for them again. An execution whose
	// pods have not started has measured nothing and is not waited for: it is
	// settled Cancelled at once and its pods are deleted.
	CancelGraceful CancelPolicy = "Graceful"
	// CancelImmediate deletes in-flight test pods now. Use it when the reason
	// for cancelling is the load itself — a facility power or cooling event,
	// where waiting for a thermal soak to finish is the opposite of what is
	// wanted. Executions killed this way are recorded as Cancelled, never as
	// Failed: the operator stopped them, the hardware did not fail them.
	CancelImmediate CancelPolicy = "Immediate"
)

// BurnInRunSpec is one execution of a BurnInProfile against a target.
type BurnInRunSpec struct {
	// ProfileRef names the BurnInProfile to run (same namespace).
	//
	// Immutable once the run has started (status.startedAt is set): the plan is
	// pinned from the profile this names, and the delivery envelope reports this
	// field as the profile that produced the verdict, so an edit would make every
	// later envelope name a profile that never ran.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ProfileRef string `json:"profileRef"`

	// Target selects the node(s) under test. Immutable once the run has
	// started, for the same reason as ProfileRef: the verdict is about the
	// nodes resolved at start, and a target edited afterwards would describe
	// hardware the run never touched.
	// +kubebuilder:validation:Required
	Target TargetSelector `json:"target"`

	// MaxConcurrentNodes caps how many nodes this run exercises at the same
	// time. DEFAULT 1 — strictly sequential.
	//
	// THIS IS A FACILITY SAFETY INTERLOCK, NOT A PERFORMANCE KNOB. Burn-in
	// deliberately drives hardware to its power and thermal limits; that is
	// the whole point of the test. Raising this multiplies real electrical
	// load and real heat in a real room. Ten nodes at full power draw is a
	// rack-level power event, and every accelerator in the run holding maximum
	// load at once is a cooling event — either can trip a breaker, exceed a
	// PDU's budget, or push inlet temperatures past what the room can carry.
	// The consequences land on hardware that was never under test.
	//
	// The default of 1 is the safe floor, and it is deliberately inconvenient:
	// a large sweep is slow at 1, and the operator raising it is the person
	// who has to have checked the circuit and the cooling headroom first. It
	// must never be raised automatically, defaulted higher "for throughput",
	// or inferred from cluster size. If a run is too slow, the answer is a
	// facility conversation, not a bigger number.
	//
	// There is a correctness reason too, on top of the facility one: concurrent
	// nodes contend for shared fabric and shared power, so a node measured
	// beside nine others under full load is not measured under the same
	// conditions as one measured alone. A bandwidth or clock verdict taken
	// under contention is not comparable to one taken sequentially.
	//
	// The ceiling is Kubernetes' own documented scalability limit for one
	// cluster. It is not a recommendation; it exists so a typo (10000 for 10)
	// is refused by the apiserver instead of being read as "no cap".
	//
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=5000
	MaxConcurrentNodes *int32 `json:"maxConcurrentNodes,omitempty"`

	// Force admits this run even when one of its targets is already held by
	// another active BurnInRun. DEFAULT false, and it should stay false.
	//
	// THIS IS THE ESCAPE HATCH ON A FACILITY INTERLOCK, not a way to go faster.
	// MaxConcurrentNodes bounds how many nodes ONE run drives at full power;
	// nothing about it bounds how many runs drive the same node, and two runs
	// each honouring a cap of 1 on the same node are two full-power soaks on one
	// machine — twice the power, twice the heat, and each run believing it is
	// compliant. That is what admission refuses, and it is why the refusal is
	// the default rather than a warning.
	//
	// The refusal is also a correctness gate, not only a facility one. Two soaks
	// contending for the same accelerators, memory bandwidth and fabric measure
	// each other rather than the hardware, so both report degraded numbers and a
	// healthy node earns a failing verdict — or, as observed on real hardware,
	// the kubelet kills one of them and the run reports exit 137 against a node
	// that was never at fault.
	//
	// Setting it is a statement that the overlap is deliberate and that the
	// power and cooling headroom has been checked by the person setting it. It
	// is recorded on the run and in the exported envelope, so a verdict produced
	// under contention can be identified as such months later.
	//
	// It does NOT disable the cordon ownership rules. A forced run still refuses
	// to take, overwrite or release a node another run has stamped, and it still
	// records the node's PRE-BURN-IN schedulability rather than the cordon it
	// finds — a forced overlap must not be able to launder another run's cordon
	// into permanent prior state.
	//
	// Immutable: admission is decided once, and a force added afterwards would
	// claim a deliberate overlap nobody decided on at the time.
	//
	// +kubebuilder:default=false
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="force is immutable; create a new BurnInRun to change it"
	Force *bool `json:"force,omitempty"`

	// Admission is what this run does when another active run already holds
	// one of its targets: Refuse (the default when empty) ends it at once in
	// Error; Queue leaves it Pending, with status.queuePosition, and admits it
	// first-come first-served per node as the runs ahead of it finish. Force
	// still wins over both.
	// +optional
	Admission AdmissionPolicy `json:"admission,omitempty"`

	// StartingDeadlineSeconds bounds how long a queued run may wait, measured
	// from its creation. Past it the run is refused in Error exactly as Refuse
	// would have refused it, so a queue can never hold a run indefinitely
	// behind a wedged one. Unset waits as long as it takes. Ignored unless
	// Admission is Queue.
	// +kubebuilder:validation:Minimum=1
	// +optional
	StartingDeadlineSeconds *int32 `json:"startingDeadlineSeconds,omitempty"`

	// Racks bounds burn-in load per rack, across every run. See RackPolicy.
	// Unset uses the operator's defaults, which by default bound nothing.
	// +optional
	Racks *RackPolicy `json:"racks,omitempty"`

	// RetryOnErrorLimit is how many extra attempts a test gets after an ERROR.
	// Default 0 — no retries.
	//
	// Retries apply to the Error phase ONLY: image pull failure, node
	// disappearing mid-test, runner crash, an exit code outside the runner
	// contract. Those say our machinery malfunctioned and the hardware was
	// never judged, and re-running is the correct response.
	//
	// A RETRY MUST NEVER RE-RUN A FAILED TEST. A Failed verdict is a
	// measurement: the hardware was judged and did not meet the threshold.
	// Re-running it until it passes launders a real hardware fault into an
	// acceptance, which is the single worst outcome this operator can produce
	// — a bad part shipped to production with a clean certificate. Marginal
	// hardware is exactly the hardware that passes on the second try. If a
	// test is genuinely flaky in a way retries would paper over, the fix is a
	// better threshold or a repeat count, both of which make the gate
	// stricter, not looser.
	//
	// Skipped is likewise never retried: a test that does not apply to this
	// hardware will not start applying to it on the next attempt.
	//
	// Each retry re-runs the full test, so the cost is bounded by
	// DeadlineSeconds. Attempts are recorded individually on the TestResult so
	// a node that only passes after three retries is visible as such, not
	// indistinguishable from one that passed first time.
	//
	// Immutable: a retry budget raised mid-run would let a run keep re-rolling
	// a node until the arithmetic came out differently.
	//
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="retryOnErrorLimit is immutable; create a new BurnInRun to change it"
	RetryOnErrorLimit *int32 `json:"retryOnErrorLimit,omitempty"`

	// DeadlineSeconds bounds the WHOLE run, measured from status.startedAt:
	// every test, every node, every repeat and every retry together.
	//
	// UNSET (nil) means a DEFAULT deadline derived from the pinned plan at
	// start, recorded in status.effectiveDeadlineSeconds: for every execution
	// of every test on every node, repeatCount x (1 + retryOnErrorLimit)
	// attempts of (the test's duration + the pod grace + DeadlineOverheadSeconds).
	// It assumes the slowest schedule (one node at a time), so a healthy run
	// finishes well inside it; its job is to turn a wedged run, which would
	// otherwise hold its cordons forever without a word, into an Error with a
	// Stuck condition and an Event.
	//
	// An explicit 0 means NO deadline, for a run that is deliberately open
	// ended. A positive value is used as given.
	//
	// Exceeding it drives the run to Error, not Failed and not Cancelled. Error
	// is correct because a run that ran out of time did not judge the hardware
	// it had not reached yet, and reporting that as a hardware verdict would
	// condemn parts that were never tested. It is not Cancelled because nobody
	// asked for it — Cancelled is reserved for an explicit request, so that a
	// consumer can tell an operator's decision from a bound being hit.
	//
	// Tests that DID complete before the deadline keep their real results.
	// A deadline stops a run; it does not retract evidence already gathered.
	//
	// This is the outer bound that keeps a run from occupying nodes forever:
	// per-test DurationSeconds bounds one execution, but repeats, retries and
	// a long node list multiply, and MaxConcurrentNodes=1 makes a wide sweep
	// long by design.
	//
	// +kubebuilder:validation:Minimum=0
	DeadlineSeconds *int32 `json:"deadlineSeconds,omitempty"`

	// DeadlineOverheadSeconds is the allowance added to the DEFAULT deadline for
	// every attempt of every execution, for what the test's own duration does
	// not cover: waiting to be scheduled, pulling an image, cordoning and
	// releasing a node. Ignored when deadlineSeconds is set.
	//
	// +kubebuilder:default=600
	// +kubebuilder:validation:Minimum=0
	DeadlineOverheadSeconds *int32 `json:"deadlineOverheadSeconds,omitempty"`

	// StallSeconds is how long a run may go without PROGRESS before it is
	// reported as stalled: no attempt recorded, no result changing phase and no
	// pod changing phase. Past it the run gets a Stalled condition, a Warning
	// Event and the burnin_run_stalled gauge. It never ends the run; only the
	// deadline does, as Error.
	//
	// UNSET (nil) derives the window from the plan: the longest single
	// attempt's budget (duration, or one segment for a segmented soak, plus the
	// pod grace and deadlineOverheadSeconds), because within that window a
	// healthy pod must have finished and so changed phase. 0 turns stall
	// reporting off. A suspended run is never stalled.
	//
	// +kubebuilder:validation:Minimum=0
	StallSeconds *int32 `json:"stallSeconds,omitempty"`

	// ResumeFrom names an earlier BurnInRun in this namespace whose
	// segmented soaks this run continues instead of starting over.
	//
	// For each segmented test, on each node, the earlier run's result is
	// imported when its first segment would launch: the segments it completed,
	// their aggregate and its continuity record (with the gap between the two
	// runs counted as a gap in load). It is imported ONLY when the earlier run
	// has finished, the result is the same test and kind on the same node
	// with the same segment length and count, and the result ended in Error or
	// Cancelled — a soak the machinery stopped. A Failed soak is never resumed
	// (a fault is a verdict and a new run does not retract it) and a Passed
	// one has nothing left to run; either starts from segment 1, as does any
	// result that does not match, and the result's message says why.
	//
	// It exists because a soak can outlive its run: a run that hit its
	// deadline, exhausted its retries during a datacenter outage, or was
	// cancelled for maintenance on day five held five days of measurement
	// that a fresh run would have to burn again.
	//
	// +optional
	ResumeFrom string `json:"resumeFrom,omitempty"`

	// Suspend pauses the run: no new test pods are launched. Executions
	// already in flight are left alone to finish and record their results —
	// suspending is not a reason to discard evidence.
	//
	// Suspend is REVERSIBLE and NON-TERMINAL. A suspended run produces no
	// verdict and reaches no terminal phase; clearing the flag resumes it from
	// where it stopped, with the results it had already recorded intact. Use
	// it for a maintenance window or a facility power constraint, where the
	// run should continue later rather than be redone.
	//
	// Cancel dominates Suspend: a run that is both suspended and cancelled
	// cancels, because a suspended run that could never be cancelled would be
	// unstoppable without deleting the object.
	//
	// +kubebuilder:default=false
	Suspend *bool `json:"suspend,omitempty"`

	// Baseline declares that this run MEASURES rather than certifies.
	//
	// Running thresholdless to gather baselines already works — a profile with
	// no thresholds passes on exit 0 and records its metrics. What did not work
	// was telling the two apart AFTERWARDS: a baseline sweep and an acceptance
	// run both deliver phase Passed, so a consumer gating cluster admission on
	// "the last run passed" would certify hardware against a run that gated
	// nothing. That is a fail-open in the reporting path, and this flag is what
	// closes it.
	//
	// IT DOES NOT SUPPRESS THRESHOLDS, and must never be made to. A run marked
	// baseline whose profile carries a gate is REFUSED at start, as a config
	// Error naming the test. Suppression would be a threshold-laundering switch —
	// a way to turn a failing acceptance run into a passing measurement run by
	// flipping a boolean — and this operator's whole premise is that a verdict
	// cannot be edited into existence. If a profile has gates it is not a
	// baseline; use a different profile.
	//
	// The flag rides into every delivered envelope, so a consumer can never
	// mistake a sweep for a certification.
	//
	// +kubebuilder:default=false
	Baseline *bool `json:"baseline,omitempty"`

	// Cancel requests that this run stop for good. It is the CANCEL_BURNIN
	// verb: an external control plane sets it, the run drives to Cancelled,
	// and every node the run cordoned is released.
	//
	// Cancel is ONE-WAY. Once the controller has observed it and begun
	// cancelling, clearing the flag does not resurrect the run; a run that
	// could un-cancel would race its own cleanup and could leave a node
	// cordoned with nothing left to uncordon it. To run again, create a new
	// BurnInRun — which is also what makes the audit trail honest, since the
	// new run has its own fingerprint and its own evidence.
	//
	// Cancelled is terminal and is NOT a hardware verdict. Tests that finished
	// before the cancel keep their real results; tests that had not run are
	// left unjudged rather than being marked failed.
	//
	// The apiserver enforces the one-way rule: once true, cancel cannot be set
	// back to false.
	//
	// +kubebuilder:default=false
	// +kubebuilder:validation:XValidation:rule="self || !oldSelf",message="cancel is one-way; a cancelled run cannot be resumed — create a new BurnInRun"
	Cancel *bool `json:"cancel,omitempty"`

	// CancelPolicy decides the fate of in-flight executions when Cancel is
	// set. Ignored unless Cancel is true.
	// +kubebuilder:default=Graceful
	CancelPolicy CancelPolicy `json:"cancelPolicy,omitempty"`

	// CancelReason is free-form text recorded on the run and carried in the
	// exported envelope, so a consumer reading a Cancelled verdict months
	// later can tell "facility power event" from "operator typo'd the target"
	// from "superseded by a newer run". A cancellation with no reason is the
	// one result nobody can act on.
	// +kubebuilder:validation:MaxLength=512
	CancelReason string `json:"cancelReason,omitempty"`

	// TTLSecondsAfterFinished garbage-collects the run (and its pods) this long
	// after it reaches a terminal phase. 0 keeps it.
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`

	// Order overrides the profile's spec.order for this run: TestMajor or
	// NodeMajor. Empty takes the profile's, and a profile that sets none is
	// TestMajor. Pinned into the plan at start, so editing it mid-run changes
	// nothing in flight.
	// +optional
	Order ExecutionOrder `json:"order,omitempty"`

	// Preflight checks the targets before the run cordons anything, and
	// refuses the run when a check fails. Unset runs no checks. See
	// PreflightSpec.
	// +optional
	Preflight *PreflightSpec `json:"preflight,omitempty"`

	// OnFailure decides what a run that settles Failed does with the nodes it
	// failed. Unset keeps them cordoned until `burnin release` (KeepCordoned);
	// `onFailure: {action: Release}` restores the old behaviour. See
	// FailurePolicy.
	// +optional
	OnFailure *FailurePolicy `json:"onFailure,omitempty"`
}

// The run conditions that say whether it has FINISHED and whether it
// SUCCEEDED, so tooling can wait on a condition (kubectl wait
// --for=condition=Complete) instead of polling and string-matching the phase.
//
// They are derived from status.phase on every status write and never decide
// anything themselves: the phase is the verdict, and these are a second
// spelling of it in the shape Kubernetes tooling expects. Their reasons are the
// phase names.
const (
	// ConditionComplete is True once the run has reached a terminal phase
	// (Passed, Failed, Error or Cancelled), and False while it is Pending or
	// Running.
	ConditionComplete = "Complete"
	// ConditionSucceeded is True only for Passed, False for any other terminal
	// phase, and Unknown while the run is still going. A Cancelled run is NOT
	// succeeded and NOT a hardware verdict: read the reason before treating
	// False as a failure.
	ConditionSucceeded = "Succeeded"
)

// AttemptTrigger says why an execution happened. It is what keeps the repeat
// rule and the retry rule from being confused for one another after the fact.
// +kubebuilder:validation:Enum=Initial;Repeat;ErrorRetry;Segment
type AttemptTrigger string

const (
	// AttemptInitial is the first execution of a test on a node.
	AttemptInitial AttemptTrigger = "Initial"
	// AttemptRepeat is an execution demanded by BurnInTestSpec.RepeatCount.
	// Repeats make the gate STRICTER: every one must pass.
	AttemptRepeat AttemptTrigger = "Repeat"
	// AttemptSegment is the next window of a soak divided by
	// BurnInTestSpec.Soak. It is neither a repeat nor a retry, and recording it
	// as either would misstate the history: the previous execution succeeded
	// AND contributed to the aggregate the verdict will be read from, where a
	// repeat is a whole test run again and a retry is a measurement that never
	// happened.
	AttemptSegment AttemptTrigger = "Segment"
	// AttemptErrorRetry is an execution granted by
	// BurnInRunSpec.RetryOnErrorLimit after a previous attempt ended in Error.
	// A retry may only ever follow an Error. If a retry is ever seen following
	// a Failed attempt, machinery has laundered a hardware verdict, and this
	// field is the evidence that it happened.
	AttemptErrorRetry AttemptTrigger = "ErrorRetry"
)

// ClaimAllocation is one device a DRA driver allocated to one of a test's
// pods: the four fields of resource.k8s.io/v1's
// DeviceRequestAllocationResult that identify it, plus where it was. See
// https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/resource-claim-v1/
type ClaimAllocation struct {
	// Node is the node the pod holding the claim ran on.
	Node string `json:"node"`
	// Claim is the pod's name for the claim (spec.resourceClaims[].name).
	Claim string `json:"claim"`
	// Request is the request within the claim this device satisfied.
	Request string `json:"request"`
	// Driver is the DRA driver that allocated it (gpu.nvidia.com,
	// compute-domain.nvidia.com, ...).
	Driver string `json:"driver"`
	// Pool is the driver's resource pool, usually the node name.
	Pool string `json:"pool"`
	// Device is the device's name within the pool (gpu-0, channel-0, ...).
	Device string `json:"device"`
}

// TestAttempt is one execution of a test on a node — one pod, one exit code,
// one set of metrics.
//
// Attempts are recorded individually rather than collapsed into the final
// phase because the shape of the attempt history IS the hardware signal. A node
// that passed on the first try and a node that passed on the fourth try after
// three errors are both "Passed" at the test level and are very different
// parts. Keeping the history is also the only way to audit the retry rule:
// every retry's predecessor must be an Error, and that is checkable here.
type TestAttempt struct {
	// Attempt is the 1-based index of this execution within the test's
	// attempt sequence on this node.
	// +kubebuilder:validation:Minimum=1
	Attempt int32 `json:"attempt"`

	// Trigger says why this execution happened.
	Trigger AttemptTrigger `json:"trigger"`

	// Node is the node this execution ran on. For Pair and Group scope it is
	// the rank-0 / initiating node; Nodes on the TestResult carries the full set.
	Node string `json:"node,omitempty"`

	// PodName is the pod that carried this execution, so a stored result can
	// still be traced back to logs and events.
	PodName string `json:"podName,omitempty"`

	// Phase is this execution's own outcome. It is not the test's outcome: a
	// test with repeats is Passed only if EVERY attempt passed, and a test
	// with retries is Passed if the LAST attempt passed after Errors.
	Phase RunPhase `json:"phase,omitempty"`

	// ExitCode is the runner's raw exit code (0 pass, 1 fail, 2 skip, anything
	// else Error). Recorded raw so an out-of-contract code stays visible as
	// the contract violation it is instead of being flattened into Error.
	ExitCode *int32 `json:"exitCode,omitempty"`

	StartedAt  *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// LastCheckpointAt is when this execution's in-progress metrics were last
	// refreshed, if BurnInTestSpec.CheckpointIntervalSeconds is enabled. While
	// the attempt is running, Metrics below are checkpoint evidence, not a
	// judged result.
	LastCheckpointAt *metav1.Time `json:"lastCheckpointAt,omitempty"`

	// Metrics are this execution's parsed metrics. Per-attempt rather than
	// merged: merging would silently discard the run where the bandwidth
	// dipped, which is the run that mattered.
	Metrics map[string]string `json:"metrics,omitempty"`

	// PartialMetrics is what an execution that ended in Error printed before
	// it was ended: a soak's last progress snapshot, the identity it read. An
	// Error carries no measurement, so these are never in Metrics and no
	// threshold reads them; they say how far the run got.
	// +optional
	PartialMetrics map[string]string `json:"partialMetrics,omitempty"`

	// Message is a human-readable outcome for this execution. The controller
	// clamps it to this bound before writing, so the schema never refuses a
	// status write over a long message.
	// +kubebuilder:validation:MaxLength=8192
	// +optional
	Message string `json:"message,omitempty"`
}

// PairMatrixSummary folds one PairSchedule test's settled pair results into
// per-node attribution.
//
// A failing pair is a fact about a LINK and stays recorded as one — every pair
// keeps its own TestResult, named "<test>-pair-<k>", naming both nodes. What a
// matrix adds is the ability to compare a node's links with each other: a node
// whose links fail with two or more DISTINCT partners is the common factor and
// is a suspect; a node that fails with exactly one partner is not condemned on
// that alone. The full rule is in docs/pair-matrix.md.
type PairMatrixSummary struct {
	// Test is the PairSchedule test's name (the prefix of its pairs' names).
	Test string `json:"test"`
	// Rail is the rail this summary covers, for a RailByRail schedule; each
	// rail is folded on its own, because a node bad on one rail is not bad on
	// the others.
	Rail string `json:"rail,omitempty"`
	// Pattern is the schedule that produced the pairs.
	Pattern PairPattern `json:"pattern,omitempty"`
	// Pairs is how many pairs the schedule planned; Waves how many node-disjoint
	// waves they were grouped into; Settled how many pairs have a terminal
	// result so far. Settled < Pairs means the fold is partial.
	Pairs   int32 `json:"pairs"`
	Waves   int32 `json:"waves"`
	Settled int32 `json:"settled"`
	// SuspectNodes are the endpoints the failing links point at.
	SuspectNodes []string `json:"suspectNodes,omitempty"`
	// SuspectLinks are failing pairs ("server<->client") that neither endpoint's
	// other links explain — the cable, port or transceiver between them, or a
	// fault the matrix cannot yet localise.
	SuspectLinks []string `json:"suspectLinks,omitempty"`
	// Nodes is the per-node evidence the fold was computed from.
	Nodes []PairMatrixNode `json:"nodes,omitempty"`

	// Metric is the measurement the matrix compares links on: the test's
	// first threshold with an ordering comparison (>= or <=), whose direction
	// decides which link is worst. Empty when the test has no such gate, and
	// then the fields below are empty too — the matrix will not guess which
	// way is better.
	Metric string `json:"metric,omitempty"`
	// Links are the settled pairs and the metric each reported.
	Links []PairMatrixLink `json:"links,omitempty"`
	// WorstLink and WorstValue are the measured link furthest in the wrong
	// direction, BestValue the best; SpreadPercent is (best-worst)/|best| as a
	// percentage. Strings, as every measured value in this API is.
	WorstLink     string `json:"worstLink,omitempty"`
	WorstValue    string `json:"worstValue,omitempty"`
	BestValue     string `json:"bestValue,omitempty"`
	SpreadPercent string `json:"spreadPercent,omitempty"`
	// Artifact is the full node-by-node matrix, written to the run's artifact
	// ConfigMap once every pair has settled.
	// +optional
	Artifact *ArtifactRef `json:"artifact,omitempty"`
}

// PairMatrixLink is one settled pair of a matrix.
type PairMatrixLink struct {
	Server string   `json:"server"`
	Client string   `json:"client"`
	Phase  RunPhase `json:"phase"`
	// Value is the pair's Metric, absent when the pair did not report it.
	Value string `json:"value,omitempty"`
}

// PairMatrixNode is one node's links within a pair matrix. Partners whose pair
// errored or skipped appear in neither list: those links were not measured.
type PairMatrixNode struct {
	Node       string   `json:"node"`
	FailedWith []string `json:"failedWith,omitempty"`
	PassedWith []string `json:"passedWith,omitempty"`
	Suspect    bool     `json:"suspect,omitempty"`
}

// TestResult is the outcome of one test within a run, aggregated over its
// attempts.
type TestResult struct {
	Name string `json:"name"`
	// Kind is the executed test's kind. It is empty on a SYNTHETIC result — one
	// that is about the run rather than about any hardware (see IsSynthetic).
	//
	// ---
	//
	// Every real BurnInTest has a Kind, so an empty one is how the controller
	// and a consumer tell the two apart; a real test named "resolve" cannot
	// shadow it. The two synthetic names are the constants below.
	Kind TestKind `json:"kind"`
	// Scope is the topology the test ran at. It is absent on a synthetic result,
	// which is about the run and not about a node, a link or a collective.
	//
	// ---
	//
	// The schema has to allow the absence: an unresolvable testRef is not a
	// Node, a Pair or a Group, and when this field was a required enum the
	// operator wrote a status its own CRD refused — the reconcile errored,
	// requeued, built the same status and was refused again, forever, and the
	// run sat with an empty status looking queued rather than broken (#391).
	// Inventing a scope to satisfy the schema would be a lie a consumer might
	// act on. Every REAL result carries one: the controller normalises an empty
	// spec scope to Node when it resolves the profile, the same reading
	// settleWithoutPod and pkg/localrun already give it, so the guarantee does
	// not rest on the apiserver having defaulted the BurnInTest.
	// +optional
	Scope TestScope `json:"scope,omitempty"`
	// Phase is the test's verdict across all attempts. With repeats it is the
	// AND of every attempt; with retries it is the outcome of the last attempt
	// after the Errors that preceded it.
	Phase RunPhase `json:"phase"`
	Nodes []string `json:"nodes,omitempty"`

	// StartedAt is when the FIRST attempt began executing, and FinishedAt is
	// when the LAST attempt ended, so the pair always spans the test's real
	// occupancy of the hardware — including the time lost to errored attempts
	// and the gaps between repeats. Anything narrower would under-report how
	// long a node was actually held.
	//
	// StartedAt is set when execution actually begins, never at scheduling
	// time: a pod that sat unschedulable for an hour did not test anything for
	// that hour, and counting the wait as test time would make a stuck run
	// look like a slow one.
	StartedAt  *metav1.Time `json:"startedAt,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// LastCheckpointAt is when the running attempt last refreshed Metrics.
	// Non-nil with a nil FinishedAt means the numbers below are a mid-flight
	// sample and no threshold has been applied to them yet.
	LastCheckpointAt *metav1.Time `json:"lastCheckpointAt,omitempty"`

	// Metrics are the parsed numeric results the thresholds were evaluated
	// against (e.g. busBandwidthGBs: "23.4", eccErrors: "0"). With repeats
	// these are the metrics of the attempt that decided the verdict — the
	// first failing attempt if the test failed, otherwise the last — so the
	// numbers here always explain the phase beside them. Per-attempt numbers
	// are in Attempts.
	Metrics map[string]string `json:"metrics,omitempty"`

	// PartialMetrics is set only when the test settled (or currently stands)
	// on an attempt that ended in Error: what that attempt printed before it
	// was ended, which the runner contract keeps out of Metrics because an
	// Error measured nothing. No threshold reads it. It explains the error.
	// +optional
	PartialMetrics map[string]string `json:"partialMetrics,omitempty"`

	// Message is a human-readable outcome (a failing threshold, the real error).
	// The controller clamps it to this bound before writing, so the schema
	// never refuses a status write over a long message.
	// +kubebuilder:validation:MaxLength=8192
	// +optional
	Message string `json:"message,omitempty"`

	// Violations lists EVERY threshold the deciding attempt did not satisfy, in
	// spec order — the same attempt Metrics came from, so the two always explain
	// the same execution. Empty unless Phase is Failed.
	//
	// Message names only the first, because that field is frozen; this is the
	// complete picture. Read Cause before acting: a Failed test can mix a
	// hardware shortfall with a broken threshold, and only the former is a
	// reason to touch a node.
	Violations []Violation `json:"violations,omitempty"`

	// NotEvaluated are the thresholds that were neither satisfied nor violated,
	// because they were never applied — a RequiredIfMeasurable gate on a metric
	// the runner declared unmeasurable.
	//
	// It is recorded as DATA rather than left in Message because the distinction
	// it carries is the one a consumer most needs and can least infer from
	// prose: a gate that did not run is not a gate that passed. A Passed test
	// whose ECC gate never applied must never be indistinguishable from one whose
	// ECC gate applied and was satisfied.
	NotEvaluated []NotEvaluated `json:"notEvaluated,omitempty"`

	// Applied are the thresholds that were evaluated and satisfied — the
	// positive counterpart to Violations and NotEvaluated, recorded regardless
	// of Phase (unlike Violations, which is empty unless Phase is Failed) so a
	// Failed test still shows which OTHER gates it cleared. Without this field
	// a Passed result could only be described by what did NOT happen — "nothing
	// failed and one gate did not run" — which reads to a consumer as though the
	// rest were checked; this is what lets it say "11 of 12 gates applied and
	// satisfied" instead (#262).
	Applied []AppliedGate `json:"applied,omitempty"`

	// Unmeasurable are the metric names the runner POSITIVELY DECLARED it cannot
	// measure on this hardware (the reserved `n/a` value).
	//
	// This is a claim about the PART, not about the run, and it is the only thing
	// that lets a RequiredIfMeasurable gate be reported as not-evaluated rather
	// than failing a healthy node. It must survive to a consumer intact:
	// "this part has no ECC" and "this part reported zero ECC errors" are
	// different statements about different hardware, and a consumer that cannot
	// tell them apart will eventually treat one as the other.
	Unmeasurable []string `json:"unmeasurable,omitempty"`

	// Artifacts are the non-metric evidence the runner returned, by REFERENCE.
	//
	// The payload lives in a run-owned ConfigMap, never here: a status is read
	// on every reconcile by every watcher, and a megabyte of dcgmi JSON inlined
	// into it would be re-transmitted on each one. The reference carries what a
	// consumer needs in order to decide whether to fetch — what it is, how big,
	// and a digest to verify what it got.
	//
	// A ref with Dropped set is evidence that was REFUSED, kept deliberately.
	// Omitting it would make "the runner produced no artifact" and "the artifact
	// was too large to keep" the same observation, and only one of those is a
	// reason to go and look at the node.
	Artifacts []ArtifactRef `json:"artifacts,omitempty"`

	// VariantAxes are the matrix labels this execution came from — {precision:
	// fp4}, {class: soak} — or empty for a test with no variants.
	//
	// Echoed so a report can group a sweep's cells without parsing them back out
	// of test names. Names are result identity and are stable, but they are
	// STRINGS: recovering "which precision was this" by splitting on a hyphen
	// works until a variant is called "fp8-dense", and then it works wrongly and
	// silently.
	// +optional
	VariantAxes map[string]string `json:"variantAxes,omitempty"`

	// RepeatsRequired is the resolved BurnInTestSpec.RepeatCount for this run:
	// how many passing executions this test owes per node. Pinned onto the
	// result so a verdict stays readable after the BurnInTest is edited.
	// +kubebuilder:validation:Minimum=0
	RepeatsRequired int32 `json:"repeatsRequired,omitempty"`

	// RepeatsCompleted is how many of those executions have passed so far.
	// Passed requires RepeatsCompleted == RepeatsRequired; a test that stopped
	// short is not passing, it is unfinished.
	// +kubebuilder:validation:Minimum=0
	RepeatsCompleted int32 `json:"repeatsCompleted,omitempty"`

	// ErrorRetries is how many attempts were spent recovering from Error. It
	// is tracked separately from repeats so retries can never be mistaken for
	// satisfying RepeatCount: an errored attempt performed no measurement and
	// therefore owes its repeat again.
	// +kubebuilder:validation:Minimum=0
	ErrorRetries int32 `json:"errorRetries,omitempty"`

	// SegmentsRequired is how many pod executions this test's soak was divided
	// into, resolved from BurnInTestSpec.Soak at run start and pinned here.
	// Zero means the test is not segmented and ran as one pod, which is every
	// test that does not set spec.soak.
	//
	// It is also the flag the reconciler branches on: a result with a positive
	// SegmentsRequired renders its verdict over AggregatedMetrics rather than
	// over any one attempt.
	// +kubebuilder:validation:Minimum=0
	SegmentsRequired int32 `json:"segmentsRequired,omitempty"`

	// SegmentsCompleted is how many segments have finished CLEANLY and
	// contributed to AggregatedMetrics.
	//
	// It does not advance for an errored segment, and that is the property the
	// whole design rests on: an Error means the segment measured nothing, so it
	// re-runs the SAME index and contributes nothing. A counter that advanced on
	// an error would silently shorten the soak by every interruption it suffered
	// — which is the failure this feature exists to prevent, reintroduced as
	// bookkeeping.
	// +kubebuilder:validation:Minimum=0
	SegmentsCompleted int32 `json:"segmentsCompleted,omitempty"`

	// SegmentSeconds is the length of one window, pinned from the plan alongside
	// SegmentsRequired.
	//
	// Recorded because SegmentsCompleted is a count and a count is not a
	// duration: "40 of 288" says how far a soak got only if the reader also knows
	// how long a window is, and neither this status nor the delivery envelope
	// carries the run's spec. Zero for an unsegmented test.
	// +kubebuilder:validation:Minimum=0
	SegmentSeconds int32 `json:"segmentSeconds,omitempty"`

	// AggregatedMetrics is the running combination of every clean segment's
	// metrics, folded by the per-metric rule in pkg/contract.AggregationFor.
	//
	// IT IS PERSISTED, and that is what makes attempt truncation and controller
	// restarts safe: the verdict is read from here and never from the attempt
	// list, so attempts may be capped and a manager may die at any point without
	// the soak losing what it measured. A metric no segment reported is absent
	// from it — a soak must never manufacture a number it did not measure, and
	// fail-closed evaluation of the absence at the end is the correct outcome.
	AggregatedMetrics map[string]string `json:"aggregatedMetrics,omitempty"`

	// InterruptedFaults sums the windowed counts (miscompares, xidEvents,
	// kernelFatalErrors and the like; see pkg/verdict.IsWindowedCount) that
	// segments reported before they ended in Error.
	//
	// An errored segment contributes nothing to AggregatedMetrics and does not
	// advance SegmentsCompleted, because it did not measure a whole window. A
	// fault it counted before it was cut short still happened, though, and a
	// retry must not erase it. It is kept here, apart from the aggregate, so it
	// can only ever count AGAINST the part: it is added to the aggregate only
	// for a gate a count can break beyond retraction (LessThanOrEqual, or Equal
	// once passed), and never for a floor that more counted work could clear.
	InterruptedFaults map[string]string `json:"interruptedFaults,omitempty"`

	// TruncatedAttempts counts the passing segments dropped from Attempts to
	// keep the status writable.
	//
	// A 72-hour soak at 15-minute segments is 288 attempt records, each with a
	// metrics map, in a status that lives in etcd and is copied into a
	// 900 KiB-capped ConfigMap sink. Attempts keeps the first, every
	// non-passing one, and the most recent passing ones; this says how many
	// uneventful segments are not shown, so an elided history is visible as
	// elided rather than as a soak that ran fewer segments than it did.
	// +kubebuilder:validation:Minimum=0
	TruncatedAttempts int32 `json:"truncatedAttempts,omitempty"`

	// Continuity says how continuously a segmented soak actually held its
	// load: how often it was interrupted, and the gaps between segments. Nil
	// for an unsegmented test.
	// +optional
	Continuity *SoakContinuity `json:"continuity,omitempty"`
	// Cycle is a node-cycle test's progress through its loop. The loop spans
	// reboots of the node and so many reconciles; this is where it survives
	// them. Nil for every other kind.
	// +optional
	Cycle *CycleProgress `json:"cycle,omitempty"`

	// ThermalCycle is a thermal cycling soak's progress (spec.soak.thermalCycle).
	// +optional
	ThermalCycle *ThermalCycleProgress `json:"thermalCycle,omitempty"`

	// RunnerImages are the runner images this test actually executed: the
	// kubelet's imageID for every runner container that started, across every
	// attempt and every pod of the unit (both ends of a Pair, every rank of a
	// Group), sorted and de-duplicated.
	//
	// ---
	//
	// Read from pod status, not from the spec, because the spec names a tag and
	// a tag can move: what a signed verdict must name is the digest that ran.
	// Absent where no runner container ever started.
	// +optional
	RunnerImages []string `json:"runnerImages,omitempty"`

	// ClaimAllocations are the devices Dynamic Resource Allocation gave this
	// test's pods through spec.resourceClaims, read from each claim's
	// status.allocation while the pod ran: one entry per allocated device per
	// node, de-duplicated across attempts. For a ComputeDomain channel claim
	// the entry with driver compute-domain.nvidia.com names the IMEX channel
	// (device channel-0 is IMEX channel 0). Evidence, never part of a verdict.
	// Absent for a test with no claims, and for a claim already deleted when
	// the operator first saw its pod running.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	ClaimAllocations []ClaimAllocation `json:"claimAllocations,omitempty"`

	// Attempts is the per-execution history, in order.
	Attempts []TestAttempt `json:"attempts,omitempty"`

	// NodeMetrics is each node's OWN readings for a Pair or Group execution,
	// keyed by node and then by registered metric name (issue #121). It is
	// never serialised into a run's status: the controller carries it in
	// memory from the harvest to the BurnInResult records, where it is stored
	// as BurnInResult.spec.nodeMetrics on each node's own record.
	NodeMetrics map[string]map[string]string `json:"-"`

	// Elided marks an in-memory stand-in for a settled result whose detail is
	// held only in its BurnInResult record: name, kind, scope, nodes and the
	// phase recorded in status.settled, and nothing else. Never serialised.
	Elided bool `json:"-"`
}

// The names of the two SYNTHETIC results — results the controller mints about
// the run itself rather than about any hardware. Both are always Error, both
// carry no Kind, no Scope and no Nodes, and each is the only place the reason
// for the run's terminal Error is recorded, which is why they are results (and
// so reach a sink) rather than conditions (which do not). The values are the
// contract's, because that is where a consumer reads them.
const (
	// SyntheticResultResolve records that the run's own spec could not be
	// resolved: a missing profile, an unresolvable testRef, a malformed
	// threshold, an unsatisfiable topology.
	SyntheticResultResolve = contract.SyntheticResultResolve
	// SyntheticResultAdmission records that the run was fine and the fleet was
	// busy: another run already held its targets and spec.force was not set.
	SyntheticResultAdmission = contract.SyntheticResultAdmission
)

// IsSynthetic reports whether this result is about the run rather than about
// hardware. Every real BurnInTest has a Kind, so an empty one is the marker; a
// real test that happens to be named "resolve" is not synthetic. The same
// predicate exists on contract.TestResult for the envelope.
func (r *TestResult) IsSynthetic() bool { return r.Kind == "" }

// Violation is one threshold a test did not satisfy, as recorded on a result.
//
// It mirrors verdict.Violation rather than reusing it, and that is forced
// rather than chosen: pkg/verdict imports this package, so importing it back
// would be a cycle. The controller maps between them in one place. If a field
// is added there, add it here too — a violation the API cannot express is a
// violation an operator never sees.
//
// Cause and Kind are deliberately NOT +kubebuilder:validation:Enum. An enum on
// a STATUS field turns every future violation kind into a rejected status
// write, which would wedge the run that discovered it — the failure mode would
// be a burn-in that cannot record why it failed. The vocabulary is documented
// in pkg/verdict and validated there, where getting it wrong costs a test
// rather than a run.
// ArtifactRef points at one piece of non-metric evidence a runner returned.
//
// It is a POINTER and not the payload; see TestResult.Artifacts for why.
type ArtifactRef struct {
	// Name is what the runner called it, e.g. "dcgmi.json", after sanitising.
	Name string `json:"name"`
	// MediaType is what the payload IS, so a renderer need not sniff it.
	MediaType string `json:"mediaType,omitempty"`
	// SizeBytes is the payload's TRUE size — including for a ref that was
	// dropped for exceeding a cap, which is the case where it matters most,
	// because "how much evidence did we lose" is the next question asked.
	// +kubebuilder:validation:Minimum=0
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// Digest is "sha256:<hex>" over the stored payload, so a consumer that
	// fetches it separately can verify it got what this verdict was about.
	Digest string `json:"digest,omitempty"`
	// ConfigMap is the run-owned ConfigMap holding the payload, and Key is the
	// entry within it. Both empty when Dropped is set.
	ConfigMap string `json:"configMap,omitempty"`
	Key       string `json:"key,omitempty"`
	// Dropped says why the evidence was not kept, and is empty when it was.
	// An artifact is evidence ABOUT a verdict and never part of one, so a
	// failure to store one is recorded here and changes no phase.
	Dropped string `json:"dropped,omitempty"`
}

// NotEvaluated is a threshold that was never applied.
//
// It mirrors pkg/verdict.NotEvaluated and pkg/contract.NotEvaluated. Three
// mirrors is unfortunate and deliberate: pkg/verdict must not import this
// package (it would be a cycle) and pkg/contract must stay free of Kubernetes
// types so a consumer can decode a verdict without client-go. The three are held
// in step by a test rather than by anyone remembering.
type NotEvaluated struct {
	// Metric is the threshold's metric name, as written in the profile.
	Metric string `json:"metric"`
	// Reason is why it was not applied (see pkg/verdict.ReasonUnmeasurable).
	Reason string `json:"reason"`
}

type Violation struct {
	// Index is the threshold's position in the test's spec.thresholds, so a
	// report can point at the offending entry rather than at the test.
	// +kubebuilder:validation:Minimum=0
	Index int32 `json:"index"`

	// Metric is the threshold's metric name, as written in the profile.
	Metric string `json:"metric"`

	// Cause says who should act, and is the field to read first:
	//
	//   Measurement — the hardware fell short. This one is about the part.
	//   Evidence    — the runner's report could not support a judgement
	//                 (metric missing, unparseable, non-finite, contradictory,
	//                 or declared unmeasurable under a gate that requires it).
	//                 The node is unjudged, not condemned.
	//   Authoring   — the threshold itself is broken. No hardware is implicated
	//                 and no node should be touched; the profile needs fixing.
	Cause string `json:"cause"`

	// Kind is the specific route, finer-grained than Cause (e.g. Unsatisfied,
	// NotReported, ThresholdValueNonNumeric). See pkg/verdict.
	Kind string `json:"kind"`

	// Reason is the full sentence explaining this violation. For the first
	// violation it is exactly the leading text of Message.
	Reason string `json:"reason,omitempty"`
	// Provenance is the threshold's own provenance: "predicted" when the bar
	// was derived from catalog specifications rather than measured on this
	// hardware, absent otherwise.
	// +optional
	Provenance string `json:"provenance,omitempty"`
}

// AppliedGate is one threshold that was evaluated and satisfied — the
// positive counterpart to Violation and NotEvaluated (#262). There is no
// Reason: the gate ran and the measurement cleared it, so its own Comparison
// and Value are the only things worth recording.
type AppliedGate struct {
	// Index is the threshold's position in the test's spec.thresholds.
	// +kubebuilder:validation:Minimum=0
	Index int32 `json:"index"`

	// Metric is the threshold's metric name, as written in the profile.
	Metric string `json:"metric"`

	// Comparison is the threshold's own comparison operator, as written in the
	// profile.
	Comparison string `json:"comparison"`

	// Value is the threshold's own comparison value, as written in the profile.
	Value string `json:"value"`
	// Provenance is the threshold's own provenance: "predicted" when Value was
	// derived from catalog specifications rather than measured on this
	// hardware, absent otherwise. A Passed result that applied one is
	// reported as "Passed (provisional thresholds)".
	// +optional
	Provenance string `json:"provenance,omitempty"`
}

const (
	// ConditionPlanExpanded reports how much work the pinned plan actually is,
	// when variants expanded it beyond the entries the profile lists.
	//
	// A profile with one gemm entry and four precision variants across eight
	// nodes at maxConcurrentNodes 1 is thirty-two sequential executions. That
	// arithmetic is not visible anywhere in the profile, and the usual way to
	// discover it is to wait. It is a condition rather than an Event because an
	// Event expires in an hour and a multi-day sweep does not.
	ConditionPlanExpanded = "PlanExpanded"

	// ConditionThresholdsSound reports what the threshold linter
	// (verdict.ValidateThresholds) made of the gates this run is about to
	// apply, evaluated once against the PINNED plan so it describes the
	// thresholds that actually decided the verdict rather than whatever the
	// profile says later.
	//
	// It is advisory and it is deliberately NOT a phase. False does not stop
	// the run and does not make it Failed: an unsound gate is one whose verdict
	// may not mean what its author intended, and refusing to run on suspicion
	// would let this operator veto profiles it merely does not understand. The
	// gates it CAN prove unusable — a name the parser drops, a value that is not
	// a finite number — never reach a condition at all; they refuse the run at
	// plan time as a config Error, because a threshold nothing can satisfy is a
	// broken profile and must never be reported as broken hardware.
	//
	// It is a condition rather than an Event on purpose. The advisory has to
	// outlive the run it describes: an Event expires in an hour and the verdict
	// is kept for as long as anyone might read it, and an acceptance record with
	// no surviving note that one of its gates was unsound is exactly the
	// situation this is here to prevent.
	ConditionThresholdsSound = "ThresholdsSound"

	// ReasonThresholdsReviewed means the linter found nothing to say. It is not
	// a claim that the thresholds are correctly CALIBRATED — no linter can judge
	// that, and the gate this project got most wrong was one it would have
	// passed clean.
	ReasonThresholdsReviewed = "Reviewed"
	// ReasonVariantsExpanded is set when a profile entry became several
	// executions.
	ReasonVariantsExpanded = "VariantsExpanded"

	// ReasonUnsoundThresholds means at least one gate evaluates but its verdict
	// does not mean what its author appears to intend — an exact comparison on a
	// continuous measurement, a gate on a metric the registry records as
	// evidence, or a gate on a metric no runner of that kind is known to emit.
	ReasonUnsoundThresholds = "UnsoundThresholds"
)

// Evidence condition.
//
// Like admission, a run without enough evidence settles Error rather than
// taking a phase of its own, and the condition is what makes the cause
// machine-readable. It is set only when the rule fires: a condition every
// passing run carried would be one nobody reads.
const (
	// ConditionEvidenceSufficient False means no required test failed or
	// errored, but on at least one target node fewer required tests settled
	// Passed than spec.minimumEvidence asks for — typically because every
	// required test skipped there. The message names the nodes.
	ConditionEvidenceSufficient = "EvidenceSufficient"

	// ReasonNoEvidence is the only reason ConditionEvidenceSufficient carries.
	// Equal to pkg/verdict.ReasonNoEvidence, which the CLI reports.
	ReasonNoEvidence = "NoEvidence"
)

// BurnInRunStatus tracks execution and the exported verdict.
// RunEstimate is the arithmetic of docs/soaks.md, computed once when the plan
// is pinned. It is a floor: scheduling, image pulls and cordon time are not
// modelled, and a retry is costed as a full extra execution.
type RunEstimate struct {
	// TotalSeconds is the best-case wall-clock of the whole run.
	TotalSeconds int64 `json:"totalSeconds"`
	// WorstCaseSeconds spends the whole retry budget on every test.
	// +optional
	WorstCaseSeconds int64 `json:"worstCaseSeconds,omitempty"`
	// NodeHours is every target node's time under load, across all tests.
	NodeHours string `json:"nodeHours"`
	// EnergyKWh is set only when the run carries the
	// burnin.glimmer.ai/node-power-watts annotation.
	// +optional
	EnergyKWh string `json:"energyKWh,omitempty"`
	// Tests is a short per-test breakdown, capped at 16 entries.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Tests []TestEstimate `json:"tests,omitempty"`
}

// TestEstimate is one test's share of a RunEstimate.
type TestEstimate struct {
	Name    string `json:"name"`
	Waves   int32  `json:"waves"`
	Seconds int64  `json:"seconds"`
}

type BurnInRunStatus struct {
	// Estimate is computed once when the plan is pinned.
	// +optional
	Estimate *RunEstimate `json:"estimate,omitempty"`
	// +kubebuilder:default=Pending
	Phase RunPhase `json:"phase,omitempty"`
	// Fingerprint is the NodeFingerprint captured at run start (what hardware
	// this verdict actually applies to).
	Fingerprint map[string]string `json:"fingerprint,omitempty"`
	StartedAt   *metav1.Time      `json:"startedAt,omitempty"`
	FinishedAt  *metav1.Time      `json:"finishedAt,omitempty"`
	// EffectiveDeadlineSeconds is the whole-run deadline in force: spec.deadlineSeconds
	// when set, otherwise the default derived from the pinned plan when the run
	// started. Written once at start and never recomputed, so a spec edit or a
	// plan change cannot move the bound under a run already executing. Unset on a
	// run that began under an older operator, which has no default deadline.
	EffectiveDeadlineSeconds *int32 `json:"effectiveDeadlineSeconds,omitempty"`
	// LastProgressTime is when the run last made progress: an attempt recorded,
	// a result changing phase, or a pod changing phase. The Progressing and
	// Stalled conditions are read against it.
	LastProgressTime *metav1.Time `json:"lastProgressTime,omitempty"`
	// ProgressMarker is a digest of what LastProgressTime was last taken
	// against. Internal bookkeeping, not an API for consumers.
	ProgressMarker string `json:"progressMarker,omitempty"`
	// Results is per-execution detail, one entry per test per node (per link
	// at Pair scope, per collective at Group scope).
	//
	// DEPRECATED as the place to read SETTLED detail: read the run's
	// BurnInResult objects instead (issue #630). Kept populated in the same
	// shape for v1alpha1 clients, but BOUNDED: every execution still in flight
	// and every synthetic result is always here, and settled ones are kept
	// while they fit what is left of a 128 KiB budget for status and
	// annotations together. Past it, settled executions are left out — Passed
	// and Skipped first, Failed last — and ResultsElided counts them. A run of
	// up to roughly 150 executions keeps every one. Every settled execution's
	// PHASE is always in Settled, and its detail is always in a BurnInResult.
	Results []TestResult `json:"results,omitempty"`

	// ResultsElided counts settled executions left out of Results to keep this
	// status writable. Their phases are in Settled and their detail is in the
	// run's BurnInResult objects.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ResultsElided int32 `json:"resultsElided,omitempty"`

	// Settled is the durable record of every settled execution's phase, one
	// entry per planned test that has any, in plan order. It is what the
	// verdict is decided from when Results has been bounded, so it is never
	// truncated.
	//
	// Phases holds one character per execution unit, in the pinned plan's
	// unit order — the plan's target order at Node scope, a single character
	// at Pair and Group scope: P Passed, F Failed, E Error, S Skipped,
	// C Cancelled, and "." for an execution that has not settled.
	// +listType=map
	// +listMapKey=test
	// +optional
	Settled []SettledTest `json:"settled,omitempty"`

	Passed int32 `json:"passed,omitempty"`
	Failed int32 `json:"failed,omitempty"`
	// Errored counts tests that produced no verdict because the machinery
	// malfunctioned. It is counted separately from Failed and must never be
	// folded into it: a summary that shows "0 failed" while eight tests never
	// ran reads as a clean sweep of hardware nothing actually measured.
	Errored int32 `json:"errored,omitempty"`
	// Skipped counts tests that do not apply to this hardware (runner exit 2).
	// Also never folded into Failed — a node that cannot run a test has not
	// failed it.
	Skipped int32 `json:"skipped,omitempty"`

	// PairMatrix is the per-node fold over each PairSchedule test's settled
	// pairs: which ENDPOINT the failing links point at. It is ATTRIBUTION, not
	// a verdict — the run's phase is decided by the pair results, exactly as
	// for any other Pair test, and nothing here changes it. See
	// docs/pair-matrix.md.
	// +optional
	PairMatrix []PairMatrixSummary `json:"pairMatrix,omitempty"`

	// CordonedNodes are the nodes this run cordoned and therefore owes an
	// uncordon. It is the durable record the cleanup path works from: without
	// it, a controller restart between cordoning a node and finishing the run
	// has no way to know which nodes it made unschedulable, and the fleet
	// silently loses capacity nothing will ever give back. Only nodes the run
	// itself cordoned are listed, so a node an administrator had already
	// cordoned is never uncordoned on the run's way out.
	CordonedNodes []string `json:"cordonedNodes,omitempty"`

	// NodeCount is how many nodes this run concerns: every target recorded in
	// PriorUnschedulable at start, plus any node a result names. It backs the
	// Nodes column.
	// +kubebuilder:validation:Minimum=0
	// +optional
	NodeCount int32 `json:"nodeCount,omitempty"`

	// NodeSummaries is a BOUNDED per-node rollup of Results: how many of each
	// node's executions settled in each phase. It is recomputed from Results on
	// every status write and decides nothing.
	//
	// It deliberately carries counts and no per-node phase. Whether a node's
	// failure fails the run depends on whether the test was required, which
	// lives in the pinned plan; a per-node "Failed" written without it would
	// condemn a node over an informational test.
	//
	// At most 512 entries. Nodes with a Failed or Error execution come first,
	// then by name, so a large run never truncates the node somebody needs to
	// look at; NodeSummariesTruncated counts the rest.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=512
	// +optional
	NodeSummaries []NodeSummary `json:"nodeSummaries,omitempty"`
	// NodeSummariesTruncated counts nodes left out of NodeSummaries by its cap.
	// +kubebuilder:validation:Minimum=0
	// +optional
	NodeSummariesTruncated int32 `json:"nodeSummariesTruncated,omitempty"`

	// FailingTests names the executions that settled Failed, as
	// "<test>/<node>[+<node>...]" (the name alone for a result naming no node),
	// in result order. At most 32; FailingTestsTruncated counts the rest.
	// Error is not listed: it is not a verdict, and is counted in Errored and
	// per node instead.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=1024
	// +optional
	FailingTests []string `json:"failingTests,omitempty"`
	// FailingTestsTruncated counts Failed executions left out of FailingTests.
	// +kubebuilder:validation:Minimum=0
	// +optional
	FailingTestsTruncated int32 `json:"failingTestsTruncated,omitempty"`

	// PriorUnschedulable is each target node's schedulability AS THE RUN FOUND
	// IT, keyed by node name, captured once when the run starts and never
	// recomputed. True means the node was already out of the scheduler before
	// this run touched it, and must be left that way.
	//
	// It exists because the answer to "was this node already cordoned?" has to
	// be a property of the RUN, not a reading taken at some arbitrary later
	// moment. A run cordons and releases a node once per wave, so the same
	// question used to be re-asked several times per run and answered from
	// whatever spec.unschedulable happened to say at that instant. Any cordon
	// the run could not attribute to itself — its own, seen after a manager
	// restart or an annotation it no longer recognises; a node an operator
	// cordoned while the burn-in was already holding it — was then recorded as
	// "pre-existing" and faithfully made PERMANENT on the way out, which is a
	// stranded cordon with a paper trail saying it was intentional.
	//
	// Captured before the first cordon and never overwritten, so it survives a
	// restart, is identical on every reconcile, and cannot be contaminated by
	// the run's own footprint. Nodes absent from the map (a target that did not
	// exist at start, or a run that began under an older operator) fall back to
	// reading the node, which is the old behaviour and no worse than it.
	PriorUnschedulable map[string]bool `json:"priorUnschedulable,omitempty"`

	// PriorCordonMarkers is what each target node carried, when the run found
	// it, that says somebody wants the node out of service: a NoSchedule or
	// NoExecute taint as "<key>:<effect>", and a cordon or quarantine
	// annotation, or the keep-cordoned annotation, as its key. Captured in the
	// same moment as PriorUnschedulable and never recomputed. Only nodes that
	// carried a marker appear.
	//
	// A release compares the node against it: a marker the node carries now
	// and did not carry then was placed by somebody else while the run held
	// the node, and the release leaves the node cordoned rather than restoring
	// the schedulability in PriorUnschedulable. A node with no entry in
	// PriorUnschedulable has no start-time reading at all, and is restored as
	// before.
	// +optional
	PriorCordonMarkers map[string][]string `json:"priorCordonMarkers,omitempty"`

	// DrainStartedAt is when an Evict drain (spec.target.drain) first evicted
	// on each node, keyed by node name. It is what the drain's timeout is
	// counted from, and it is durable so a manager restart does not restart the
	// clock. An entry is removed once that node's drain completes or expires.
	// +optional
	DrainStartedAt map[string]metav1.Time `json:"drainStartedAt,omitempty"`
	// QueuePosition is, while the run is queued, how many active runs are
	// ahead of it on its targets: 1 means it is next. Zero (absent) once it is
	// admitted, and for a run that was never queued.
	// +optional
	QueuePosition int32 `json:"queuePosition,omitempty"`

	// RackVerdicts holds one verdict per (Rack-scope test, rack), derived
	// from the trays' results. Absent when the profile has no Rack-scope test.
	// +optional
	RackVerdicts []RackVerdict `json:"rackVerdicts,omitempty"`

	// TopologyVerdicts rolls the same Rack-scope trays up by scale-up domain,
	// fabric rail and power feed: one verdict per (test, kind, name), over
	// the targeted trays that node labels and annotations place there.
	// Absent when no target names any of them.
	// +optional
	TopologyVerdicts []TopologyVerdict `json:"topologyVerdicts,omitempty"`

	// AdmittedCeilings are the BurnInPolicy ceilings this run was admitted
	// under, held for its whole life. Absent when no policy was in force.
	// +optional
	AdmittedCeilings *AdmittedCeilings `json:"admittedCeilings,omitempty"`

	// SinkStatus records the last export attempt per sink.
	SinkStatus map[string]string `json:"sinkStatus,omitempty"`

	// PendingDeliveries are the Running and TestCompleted envelopes not yet
	// settled at every sink. Recorded in the same write as the result they
	// announce, so an operator restart re-sends them; cleared once they
	// settle or the run reaches a verdict, whose envelope carries them.
	// +listType=atomic
	// +optional
	PendingDeliveries []PendingDelivery `json:"pendingDeliveries,omitempty"`

	// DeliverySequence is the highest envelope sequence this run has assigned.
	// Every envelope carries a per-run sequence, assigned once when the delivery
	// becomes owed and never reused, so a receiver can order envelopes the
	// outbox's parallel workers delivered out of order. The terminal envelope's
	// sequence is the last one assigned, so it is this value once the run is
	// terminal. Absent on a run that has assigned none.
	// +optional
	DeliverySequence int64 `json:"deliverySequence,omitempty"`

	// CheckpointDelivery is the envelope sequence assigned to the run's latest
	// checkpoint, so a retry or a replay after an operator restart carries the
	// same one. Absent until the run's first checkpoint.
	// +optional
	CheckpointDelivery *CheckpointDelivery `json:"checkpointDelivery,omitempty"`

	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Conditions are keyed by type, which the controller already guarantees
	// (it only ever sets them through meta.SetStatusCondition).
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Stages are the folded verdicts of the profile's mixed-load stages, one
	// per (stage, node), recorded once every member has settled on the node.
	// Absent for a profile without stages.
	// +optional
	Stages []StageResult `json:"stages,omitempty"`
}

// PendingDelivery is one envelope a run still owes its sinks.
type PendingDelivery struct {
	// Reason is the envelope's reason.
	Reason string `json:"reason"`
	// Key is the event key the envelope's deliveryId is derived from.
	Key string `json:"key"`
	// Since is when it became owed; the delivery max age counts from it.
	Since metav1.Time `json:"since"`
	// Sequence is the envelope sequence assigned when it became owed, so a
	// replay carries the same one. Absent on an entry an older operator wrote.
	// +optional
	Sequence int64 `json:"sequence,omitempty"`
}

// CheckpointDelivery pairs a checkpoint with the envelope sequence it was
// assigned.
type CheckpointDelivery struct {
	// Checkpoint is the checkpoint's own number, the envelope's
	// checkpointSequence.
	Checkpoint int64 `json:"checkpoint"`
	// Sequence is the envelope sequence assigned to it.
	Sequence int64 `json:"sequence"`
}

// SettledTest is one planned test's line in BurnInRunStatus.Settled.
type SettledTest struct {
	// Test is the planned test's name.
	// +kubebuilder:validation:MinLength=1
	Test string `json:"test"`
	// Phases is one character per execution unit of the test, in plan order.
	// See BurnInRunStatus.Settled for the alphabet.
	Phases string `json:"phases"`
}

// NodeSummary is one node's line in BurnInRunStatus.NodeSummaries: how many of
// the executions naming this node settled in each phase. A Pair or Group
// execution counts once for every node it names.
type NodeSummary struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Minimum=0
	Passed int32 `json:"passed,omitempty"`
	// +kubebuilder:validation:Minimum=0
	Failed int32 `json:"failed,omitempty"`
	// +kubebuilder:validation:Minimum=0
	Errored int32 `json:"errored,omitempty"`
	// +kubebuilder:validation:Minimum=0
	Skipped int32 `json:"skipped,omitempty"`
	// +kubebuilder:validation:Minimum=0
	Cancelled int32 `json:"cancelled,omitempty"`
	// Unfinished counts executions still Pending or Running.
	// +kubebuilder:validation:Minimum=0
	Unfinished int32 `json:"unfinished,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bir,categories=burnin
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.startedAt) || (self.spec.profileRef == oldSelf.spec.profileRef && self.spec.target == oldSelf.spec.target)",message="spec.profileRef and spec.target are immutable once the run has started"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.startedAt) || ((has(self.spec.baseline) && self.spec.baseline) == (has(oldSelf.spec.baseline) && oldSelf.spec.baseline) && (has(self.spec.force) && self.spec.force) == (has(oldSelf.spec.force) && oldSelf.spec.force))",message="spec.baseline and spec.force are immutable once the run has started"
// +kubebuilder:printcolumn:name="Profile",type=string,JSONPath=`.spec.profileRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Baseline",type=boolean,JSONPath=`.spec.baseline`,priority=1
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.nodeCount`
// +kubebuilder:printcolumn:name="Queue",type=integer,JSONPath=`.status.queuePosition`,priority=1
// +kubebuilder:printcolumn:name="Passed",type=integer,JSONPath=`.status.passed`
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=`.status.failed`
// +kubebuilder:printcolumn:name="Errored",type=integer,JSONPath=`.status.errored`
// +kubebuilder:printcolumn:name="Skipped",type=integer,JSONPath=`.status.skipped`
// +kubebuilder:printcolumn:name="Estimate",type=integer,JSONPath=`.status.estimate.totalSeconds`,description="Best-case wall-clock in seconds"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BurnInRun is one execution of a BurnInProfile against a target.
type BurnInRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInRunSpec   `json:"spec,omitempty"`
	Status            BurnInRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInRunList contains a list of BurnInRun.
type BurnInRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInRun `json:"items"`
}
