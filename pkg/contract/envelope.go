// Package contract defines the versioned document this operator delivers to a
// BurnInSink, and the metric-naming rules that document's contents obey.
//
// It is deliberately free of Kubernetes types. A consumer of burn-in results
// needs to decode an envelope, not to reconcile a cluster; making it import
// client-go to read a verdict would be a tax on every adopter. Everything here
// is plain Go with JSON tags, so the package is cheap to depend on.
//
// This is the ONLY integration seam with an external control plane. Changing a
// field's meaning changes it for every consumer at once, so the envelope is
// versioned and additive: add fields, do not repurpose them.
package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Version identifies the envelope schema. Consumers should reject an envelope
// whose Version they do not recognise rather than guess at its shape.
const Version = "burnin.glimmer.ai/v1alpha1"

// SchemaVersion is the envelope schema this build writes, carried on the wire
// as Envelope.SchemaVersion. It is "v" followed by SchemaMajor.
//
// v1 is a SUMMARY-ONLY envelope: every delivery carries the run's cumulative
// state (phase, summary, every result, stage and pair-matrix fold), one per run
// event as the outbox delivers it, so a consumer can act on any single
// envelope without having seen the ones before it. Envelopes that carry only
// what changed (deltas) were deferred to a later major by decision on
// 2026-12-12, and must not be added within v1: a reader that treats each
// envelope as the whole run would silently under-count from a delta.
const SchemaVersion = "v1"

// SchemaMajor is the major version of the envelope schema this build
// understands; SchemaVersion is its wire form.
//
// It increments only on a breaking change (a field removed, retyped or given a
// new meaning, or an envelope that no longer carries the whole run, such as a
// delta). Additive changes do not move it. A reader ignores unknown fields but
// refuses an envelope whose major is greater than this: it cannot know what
// changed meaning, and guessing is how a measurement run gets read as a
// certification.
const SchemaMajor = 1

// Reason is why a delivery was sent. It exists so a receiver can tell a routine
// progress update from a terminal verdict without diffing state.
type Reason string

const (
	// ReasonPhaseChanged is sent when a run enters a new phase, including the
	// terminal one. This is the delivery a consumer gates acceptance on.
	ReasonPhaseChanged Reason = "RunPhaseChanged"
	// ReasonTestCompleted is sent when a single test within a run finishes.
	ReasonTestCompleted Reason = "TestCompleted"
	// ReasonCheckpoint is a periodic cumulative summary of a still-running run.
	// A multi-day thermal soak would otherwise deliver nothing between start and
	// finish, leaving a consumer unable to distinguish "soaking" from "wedged".
	ReasonCheckpoint Reason = "Checkpoint"
)

// Reasons is every delivery reason this contract defines.
//
// It exists so a test can be TOTAL over them. A test that hard-codes the list
// stops covering the day somebody adds a fourth, and the properties asserted
// per reason — that the summary tallies every execution, that the envelope
// validates — are exactly the ones a new delivery path would be easiest to get
// wrong on and hardest to notice.
//
// Adding a Reason means adding it here, and TestReasonsIsComplete reads this
// file's own constants to make sure you did — otherwise forgetting would
// silently narrow every test that ranges over it, which is the failure mode a
// list like this exists to prevent and the one it would otherwise cause.
var Reasons = []Reason{ReasonPhaseChanged, ReasonTestCompleted, ReasonCheckpoint}

// RunRef identifies the run a delivery describes.
type RunRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// UID is the Kubernetes object UID. It is the stable identity across the
	// run's lifetime; Name alone can be reused after a run is garbage-collected.
	UID string `json:"uid"`
	// Profile is the BurnInProfile this run executed.
	Profile string `json:"profile,omitempty"`
}

// TestResult is one test's outcome, flattened out of the CRD status.
//
// A result is usually about hardware. Two are not: a run that could not START
// records why as a SYNTHETIC result, because this is the only thing in the
// envelope that carries a message. Name "resolve" means the run's own spec
// could not be resolved (a missing profile, a testRef naming no test, a
// malformed threshold); "admission" means the fleet was busy and spec.force
// was not set. Both are Phase Error, both have an EMPTY Kind and no Scope and
// no Nodes — and the empty Kind is the marker (see IsSynthetic), never the
// name, because a real test may be called "resolve". A consumer that validates
// Kind as non-empty or Scope as one of three values rejects exactly the
// delivery that says the run was misconfigured.
type TestResult struct {
	Name string `json:"name"`
	// Kind is the TestKind. Empty on a synthetic result.
	Kind string `json:"kind"`
	// Scope is Node, Pair or Group. Absent on a synthetic result.
	Scope      string     `json:"scope,omitempty"`
	Phase      string     `json:"phase"`
	Nodes      []string   `json:"nodes,omitempty"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	// Metrics are the parsed numeric results thresholds were evaluated against.
	// Keys obey the naming rules in metrics.go.
	Metrics map[string]string `json:"metrics,omitempty"`
	// Message is the human-readable outcome: the failing threshold, or the
	// underlying error when Phase is Error.
	//
	// It names only the FIRST violation, because that field is frozen. Violations
	// below is the complete picture; a consumer must not parse this.
	Message string `json:"message,omitempty"`

	// Violations are every threshold this test failed, in spec order.
	//
	// Before this existed a consumer saw one sentence of prose and had to parse
	// English to learn whether a node was implicated — and a run that failed
	// three gates for three different reasons delivered as one sentence about the
	// first. Read Cause before acting: a Failed test can mix a hardware shortfall
	// with a broken threshold, and only the former is a reason to touch a node.
	Violations []Violation `json:"violations,omitempty"`

	// NotEvaluated are thresholds that were never applied, so a consumer can tell
	// a gate that did not run from a gate that passed without reading prose.
	NotEvaluated []NotEvaluated `json:"notEvaluated,omitempty"`

	// Applied are the thresholds that were evaluated and satisfied — the
	// positive counterpart to Violations and NotEvaluated, and the denominator
	// a consumer otherwise has no way to ask for. Without it, "nothing failed
	// and one gate did not run" is the strongest statement a Passed result can
	// make, and that reads to a reader as though the rest were checked. With
	// it: "11 of 12 gates applied and satisfied; eccErrors was not applied
	// because the part cannot measure it" (#262).
	Applied []AppliedGate `json:"applied,omitempty"`

	// Unmeasurable are the metric names the runner positively declared it cannot
	// measure on this hardware. A claim about the PART: "this part has no ECC"
	// and "this part reported zero ECC errors" are different statements, and a
	// consumer that cannot distinguish them will eventually treat one as the
	// other.
	Unmeasurable []string `json:"unmeasurable,omitempty"`

	// Artifacts are the non-metric evidence the runner returned, by reference.
	Artifacts []ArtifactRef `json:"artifacts,omitempty"`

	// VariantAxes are the matrix labels this execution came from — {precision:
	// fp4}, {class: soak} — or empty for a test with no variants. A consumer
	// groups a sweep's cells by these rather than by parsing test names, which
	// stops working the moment a variant is called "fp8-dense".
	VariantAxes map[string]string `json:"variantAxes,omitempty"`

	// Segments describes a SEGMENTED SOAK, and is absent for an ordinary
	// execution — absence is the signal, so a consumer reads `null` as "this was
	// one pod" rather than comparing a zero against a sentinel.
	//
	// Without it, "40 of 288 segments" and "288 of 288" arrive looking identical,
	// and they are different statements about a node. Metrics alone cannot
	// separate them: the same map is a fold across 288 windows in one case and a
	// single reading in the other, and a consumer has no way to know which it is
	// holding.
	Segments *SegmentSummary `json:"segments,omitempty"`

	// RunnerImages are the runner images this test actually EXECUTED, sorted
	// and de-duplicated across every attempt and every pod of the unit.
	//
	// In-cluster each is the kubelet's report of the runner container's image
	// (pod status imageID), normally "registry/repo@sha256:…": the digest that
	// ran, not the tag that was asked for. From `burnin run` each is the image
	// reference the CLI resolved and handed to the container runtime, which is
	// a digest only where the reference was pinned by one. Absent on a
	// synthetic result and where no container started: absence means "no image
	// is known to have run", never "the default image ran".
	//
	// A signed verdict's predicate names these as the code that measured the
	// hardware, so a runner defect found later can be traced to the verdicts
	// it produced.
	RunnerImages []string `json:"runnerImages,omitempty"`

	// ClaimAllocations are the devices Dynamic Resource Allocation gave this
	// test's pods through the test's resourceClaims: one entry per allocated
	// device per node, de-duplicated across attempts, read from each claim's
	// status.allocation while the pod ran. For an NVIDIA ComputeDomain claim
	// the entry with driver compute-domain.nvidia.com names the IMEX channel
	// (device channel-0 is IMEX channel 0). Evidence about what the test ran
	// on, never part of its verdict. Absent for a test with no claims and for
	// a claim already deleted when the operator first saw its pod running.
	ClaimAllocations []ClaimAllocation `json:"claimAllocations,omitempty"`
}

// ClaimAllocation is one device a DRA driver allocated to one of a test's
// pods. It mirrors api/v1alpha1.ClaimAllocation; TestMirroredStructsAgree
// holds the two in step.
type ClaimAllocation struct {
	// Node is the node the pod holding the claim ran on.
	Node string `json:"node"`
	// Claim is the pod's name for the claim.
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

// The names of the two synthetic results. See TestResult.
const (
	SyntheticResultResolve   = "resolve"
	SyntheticResultAdmission = "admission"
)

// IsSynthetic reports whether this result is about the run rather than about
// hardware: no test was executed and Scope and Nodes are absent. The marker is
// the empty Kind, which every real BurnInTest has.
func (r *TestResult) IsSynthetic() bool { return r.Kind == "" }

// Violation is one threshold a test failed.
//
// It mirrors api/v1alpha1.Violation and pkg/verdict's violation shape. The
// duplication is deliberate — this package must stay free of Kubernetes types so
// a consumer can decode a verdict without client-go — and the three are held in
// step by TestMirroredStructsAgree rather than by anyone remembering.
type Violation struct {
	// Index is the threshold's position in the test's spec.thresholds.
	Index int32 `json:"index"`
	// Metric is the threshold's metric name, as written in the profile.
	Metric string `json:"metric"`
	// Cause says WHO SHOULD ACT and is the field to read first:
	// Measurement (the hardware fell short), Evidence (the runner's report could
	// not support a judgement — the node is unjudged, not condemned), or
	// Authoring (the threshold itself is broken; no node should be touched).
	Cause string `json:"cause"`
	// Kind is the specific route, finer-grained than Cause.
	Kind string `json:"kind"`
	// Reason is the human-readable detail.
	Reason string `json:"reason,omitempty"`
	// Provenance is the threshold's own provenance: "predicted" when the bar
	// was derived from catalog specifications rather than measured on this
	// hardware, absent otherwise. A Measurement violation of a predicted bar is
	// still a part below a deliberately loose floor, but the floor is a
	// prediction, and the fix may be the prediction.
	Provenance string `json:"provenance,omitempty"`
}

// AppliedGate is one threshold that was evaluated and satisfied.
//
// It mirrors api/v1alpha1.AppliedGate and pkg/verdict.AppliedGate; the three
// are held in step by TestMirroredStructsAgree, for the same reason Violation
// is duplicated rather than shared. Unlike Violation, there is no Reason: the
// gate ran and the measurement cleared it, so its own Comparison and Value
// are the only things worth saying.
type AppliedGate struct {
	// Index is the threshold's position in the test's spec.thresholds.
	Index int32 `json:"index"`
	// Metric is the threshold's metric name, as written in the profile.
	Metric string `json:"metric"`
	// Comparison is the threshold's own comparison operator.
	Comparison string `json:"comparison"`
	// Value is the threshold's own comparison value, as written in the profile.
	Value string `json:"value"`
	// Provenance is the threshold's own provenance: "predicted" when Value was
	// derived from catalog specifications rather than measured on this
	// hardware, absent otherwise. See TestResult.ProvisionalThresholds.
	Provenance string `json:"provenance,omitempty"`
}

// ProvisionalThresholds reports whether any gate this result satisfied was a
// predicted one. A Passed result for which this is true passed against bars
// nobody has measured on this part, and is reported as VerdictPassedProvisional.
func (r *TestResult) ProvisionalThresholds() bool {
	for _, a := range r.Applied {
		if a.Provenance == string(ProvenancePredicted) {
			return true
		}
	}
	return false
}

// AnyProvisionalThresholds reports whether any result satisfied a predicted
// gate. It is how Envelope.ProvisionalThresholds is computed, by every producer.
func AnyProvisionalThresholds(results []TestResult) bool {
	for i := range results {
		if results[i].ProvisionalThresholds() {
			return true
		}
	}
	return false
}

// VerdictLabel is how a report names a phase. It is the phase itself, except
// that a Passed run whose gates included predicted ones is "Passed (provisional
// thresholds)": the hardware cleared every bar, and some of those bars were
// derived from specifications rather than measured on this part. The phase a
// consumer switches on is still Passed; this is the words a human reads.
func VerdictLabel(phase string, provisional bool) string {
	if phase == string(PhasePassed) && provisional {
		return VerdictPassedProvisional
	}
	return phase
}

// ArtifactRef points at one piece of non-metric evidence a runner returned.
//
// Mirrors v1alpha1.ArtifactRef; internal/sink.TestMirroredStructsAgree keeps the
// two in step. The payload is NOT in the envelope: a consumer that wants it
// fetches the named ConfigMap, and one that only wants the verdict is not made
// to carry a megabyte of dcgmi JSON to get it.
type ArtifactRef struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	Digest    string `json:"digest,omitempty"`
	ConfigMap string `json:"configMap,omitempty"`
	Key       string `json:"key,omitempty"`
	Dropped   string `json:"dropped,omitempty"`
}

// SegmentSummary says how a segmented soak was executed, and how much of it
// actually burned.
//
// A soak is divided into a sequence of shorter pods so that an eviction costs
// one window instead of the week. That is a SCHEDULING decision and it
// deliberately does not change the verdict — thresholds are applied once, at the
// end, to the fold — so a consumer cannot tell from Phase or Metrics how a test
// was run. This is where it is told.
//
// HOW THE METRICS COMBINED is not repeated here. Each metric's rule is declared
// beside its name in the registry and answered by AggregationFor, which is a
// single source of truth a consumer can query; copying 40 rules onto every
// result would let the envelope and the registry disagree about the same name.
// A consumer reading a result whose Segments is non-nil should treat Metrics as
// a FOLD and call AggregationFor to learn how each key was combined.
type SegmentSummary struct {
	// Completed counts only the segments that finished CLEANLY and contributed to
	// the fold. It does not advance for an interruption, so
	// Completed < Required on a terminal result means the soak was cut short —
	// which is the fact this whole type exists to make reachable.
	Completed int32 `json:"completed"`
	// Required is how many segments the declared duration was divided into.
	Required int32 `json:"required"`
	// SegmentSeconds is the length of one window. Present so a consumer can
	// reconstruct how much time Completed represents without knowing the run's
	// spec, which it does not receive.
	SegmentSeconds int32 `json:"segmentSeconds,omitempty"`
	// TruncatedAttempts is how many passing segments were dropped from the
	// attempt history to keep the status writable.
	//
	// Without it a consumer counting delivered attempts silently undercounts, and
	// never learns that it did. The verdict is unaffected — it is read from the
	// persisted fold and never from the attempt list — but "there were 288 of
	// these and you are seeing 17" is something only the operator can say.
	TruncatedAttempts int32 `json:"truncatedAttempts,omitempty"`
}

// NotEvaluated is a threshold that was neither satisfied nor violated because it
// was never applied.
type NotEvaluated struct {
	Metric string `json:"metric"`
	Reason string `json:"reason"`
}

// Summary is the run's tally, in units of per-(test, node) EXECUTIONS — a
// 2-test profile against 3 nodes finishes with up to 6 in these counters, so
// consumers must not gate on passed == number-of-tests.
//
// ALL FOUR TERMINAL OUTCOMES ARE COUNTED, one entry per Results element. That
// changed in v0.6.0 and the change is the reason this paragraph is worded
// carefully: through v0.5.0 the struct carried only Passed and Failed, and this
// comment told consumers that "Skipped and Errored executions appear in neither
// counter; Results carries their phases". A consumer who followed that advice
// wrote a walk over Results to recover them — correctly — and if it now ALSO
// adds the new counters it double-counts every execution that did not pass.
//
// So: read the counters, or walk Results, but not both. The two are the same
// tally by construction.
//
// The four are kept separate rather than folded together for the reason
// recount() keeps them separate in the status: an Errored execution measured
// nothing and a Skipped one did not apply, and neither is a hardware verdict.
//
// On a CHECKPOINT the run has not finished, so executions still in flight are
// counted in none of the four and the sum is less than the number of Results.
type Summary struct {
	Passed int32 `json:"passed"`
	Failed int32 `json:"failed"`
	// Errored and Skipped complete the tally. Without them the summary counted
	// two of the four phases and could not answer the question every consumer
	// asks first — "how many executions did not pass" — which is the one thing a
	// summary is for. A summary reading "0 failed" beside eight executions that
	// never ran would be a clean sweep of hardware nobody measured.
	Errored int32 `json:"errored"`
	Skipped int32 `json:"skipped"`
}

// ClusterRef identifies the cluster a delivery came from.
//
// Ingest is per-cluster and authenticated per-cluster, so a receiver can infer
// origin from the credential — which works right up until anyone aggregates,
// replays or archives envelopes, at which point the document is not
// self-describing. A stored envelope should be portable evidence on its own.
//
// Both fields are optional and an operator with neither configured emits
// neither. Name is NEVER guessed: it comes from an explicit --cluster-name flag,
// because a guessed cluster identity that is wrong is worse than an absent one —
// it attributes a verdict to the wrong fleet.
type ClusterRef struct {
	Name string `json:"name,omitempty"`
	// UID is the kube-system namespace UID, which is the closest thing
	// Kubernetes has to a stable cluster identity. Read once at manager start.
	UID string `json:"uid,omitempty"`
}

// Progress says how far a run is through the executions it planned.
//
// Without it a consumer can count the results it has seen but not the results
// still owed, so "3 of ?" is the most a progress display can say. The operator
// pins the execution plan when the run starts, so the denominator does not move
// while the run is in flight.
//
// Present on deliveries from an operator that sends it; absent on older ones,
// which a consumer must read as not observed and never as zero.
type Progress struct {
	// PlannedExecutions is how many executions the pinned plan holds, counted as
	// results are: one per target node for each Node-scope test, and one for each
	// Pair or Group-scope test. A test's repeats are one execution, as they are
	// one result.
	PlannedExecutions int32 `json:"plannedExecutions"`
	// Nodes are the plan's target nodes, in the order the plan lists them.
	Nodes []string `json:"nodes,omitempty"`
	// CurrentNodes are the nodes with an execution in flight at this delivery, in
	// the order of Nodes. Empty when none is, as on a terminal delivery.
	CurrentNodes []string `json:"currentNodes,omitempty"`
}

// Envelope is the delivered document: a summary of the whole run at the moment
// of one delivery. See SchemaVersion for why it is never a delta.
type Envelope struct {
	Version string `json:"version"`
	// SchemaVersion is the schema this envelope was written to, "v<major>"
	// (SchemaVersion). The operator and the CLI always set it; it is absent on
	// envelopes from releases that predate it, which are v1. A reader refuses a
	// major it does not understand; see CheckReadable.
	SchemaVersion string `json:"schemaVersion,omitempty"`

	// Baseline says this run MEASURED rather than certified.
	//
	// Without it a thresholdless sweep and an acceptance run both deliver
	// phase Passed, and a consumer gating admission on "the last run passed"
	// certifies hardware against a run that gated nothing. The operator refuses
	// to combine the flag with thresholds, so a true value here means the run
	// carried no gates at all — it is a statement about what the verdict is
	// WORTH, not a hint.
	//
	// It is sent when false as well. Operators before v0.10.4 left a false value
	// out, so a consumer cannot tell an absent key from an operator that predates
	// the field, and reads it as unknown gating (glimmer#5206).
	Baseline bool `json:"baseline"`
	// ProvisionalThresholds says at least one gate a result satisfied was
	// PREDICTED: derived from catalog specifications for a part nobody has
	// measured yet, rather than from a measured baseline. A Passed run with this
	// set is "Passed (provisional thresholds)". The phase is still Passed,
	// because every bar was cleared; what is provisional is the bars. Which
	// gates were predicted is each result's applied[].provenance.
	//
	// Sent when false, for the reason Baseline is.
	ProvisionalThresholds bool `json:"provisionalThresholds"`
	// DeliveryID is the idempotency key. It is DERIVED, not random: a retry of
	// the same delivery carries the same ID, so a receiver that has already
	// applied it can discard the duplicate. See NewDeliveryID.
	DeliveryID string    `json:"deliveryId"`
	Reason     Reason    `json:"reason"`
	SentAt     time.Time `json:"sentAt"`

	Run RunRef `json:"run"`
	// Producer is the build that produced this envelope. See Producer.
	Producer *Producer `json:"producer,omitempty"`
	// Cluster identifies where this delivery came from. Optional; see ClusterRef.
	Cluster *ClusterRef `json:"cluster,omitempty"`
	Phase   string      `json:"phase"`

	// CancelReason is the reason recorded on a cancelled run.
	//
	// Present only when Phase is Cancelled. Without it a cancelled delivery gives
	// a consumer no way to tell an operator-requested stop from a deadline
	// expiry, and those mean opposite things about the hardware: one is a human
	// deciding to stop, the other is a test that ran out of time and measured
	// nothing.
	CancelReason string `json:"cancelReason,omitempty"`

	// CheckpointSequence orders checkpoints within one run.
	//
	// Present only when Reason is Checkpoint. The value already exists — it is
	// what makes DeliveryID stable across retries — and without it a consumer
	// receiving checkpoints out of order cannot put them back in order, which is
	// exactly what a long soak's progress record is for.
	CheckpointSequence int `json:"checkpointSequence,omitempty"`
	// Sequence orders every envelope within one run, whatever its Reason.
	//
	// The outbox delivers with parallel workers and retries, so a run's
	// envelopes can arrive in any order: a Running phase change after the
	// Passed one, a TestCompleted after the verdict. SentAt cannot put them
	// back (it is when the attempt was built), and CheckpointSequence covers
	// checkpoints only. Sequence is assigned once, when the delivery becomes
	// owed, and persisted with the run's record of what it owes, so a retry or
	// a replay after an operator restart carries the same value. It is
	// strictly increasing per run in the order the operator owed the
	// deliveries, and may have gaps. The terminal phase change carries the
	// run's highest.
	//
	// Absent (zero) from producers that predate it, from the burnin CLI, and
	// on a delivery an older operator recorded as owed: absence means "not
	// ordered", never "first".
	Sequence int64 `json:"sequence,omitempty"`
	// Fingerprint is the hardware this verdict applies to, captured at run
	// start. A verdict without it is not portable evidence.
	Fingerprint map[string]string `json:"fingerprint,omitempty"`
	Results     []TestResult      `json:"results,omitempty"`
	Summary     Summary           `json:"summary"`
	// Progress is the run's planned executions and the nodes under test. Optional;
	// see Progress.
	Progress *Progress `json:"progress,omitempty"`
	// Stages are the folded verdicts of the profile's mixed-load stages, one per
	// (stage, node), present once every member has settled there. Absent for a
	// profile without stages — absence is the signal, not an empty list.
	//
	// Each member also appears in Results with its own verdict. What a stage
	// adds is the one fact no member result can carry: whether the node was
	// under every member's load AT THE SAME TIME. A run whose results all
	// passed can still settle Error because a required stage's members never
	// overlapped, and without this a consumer would see a run Error with no
	// result that explains it.
	Stages []StageResult `json:"stages,omitempty"`
	// PairMatrix is the per-node fold and link comparison of each pair-schedule
	// test (see PairMatrixSummary). ADDITIVE and optional: absent when the run
	// scheduled no matrix, and absent from every envelope an older producer
	// wrote, so a consumer must treat absence as "not a matrix run" and never
	// as "no suspects". It is ATTRIBUTION, never a verdict: Phase and Results
	// already decide, and nothing here changes them.
	PairMatrix []PairMatrixSummary `json:"pairMatrix,omitempty"`
}

// StageResult is one mixed-load stage's folded verdict on one node.
type StageResult struct {
	// Name is the stage name the profile gave its members.
	Name string `json:"name"`
	// Node is the node the stage ran on.
	Node string `json:"node"`
	// Phase folds the members with Error > Failed > Cancelled > Skipped >
	// Passed, and is Error when members that all passed never ran together.
	Phase string `json:"phase"`
	// Tests are the members' result names; each is in Results.
	Tests []string `json:"tests"`
	// WindowSeconds is the combined window the members were planned to share.
	WindowSeconds int32 `json:"windowSeconds,omitempty"`
	// OverlapSeconds is how long every member that applied load was running at
	// once. Sent when zero: a zero overlap is the measurement that makes a
	// stage Error, and an absent key would read as "not reported".
	OverlapSeconds int64      `json:"overlapSeconds"`
	OverlapStart   *time.Time `json:"overlapStartedAt,omitempty"`
	OverlapEnd     *time.Time `json:"overlapEndedAt,omitempty"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`
	Message        string     `json:"message,omitempty"`
}

// PairMatrixSummary mirrors v1alpha1.PairMatrixSummary; internal/sink's
// TestMirroredStructsAgree keeps the two in step.
//
// Every pair of the matrix is also an ordinary entry in Results, naming both of
// its nodes, and that is the verdict. This says which ENDPOINT the failing links
// point at: a node is a suspect when it failed with two or more distinct
// partners, or with its only measured partner while that partner passed with
// somebody else. One failing link condemns neither endpoint.
type PairMatrixSummary struct {
	Test          string           `json:"test"`
	Rail          string           `json:"rail,omitempty"`
	Pattern       string           `json:"pattern,omitempty"`
	Pairs         int32            `json:"pairs"`
	Waves         int32            `json:"waves"`
	Settled       int32            `json:"settled"`
	SuspectNodes  []string         `json:"suspectNodes,omitempty"`
	SuspectLinks  []string         `json:"suspectLinks,omitempty"`
	Nodes         []PairMatrixNode `json:"nodes,omitempty"`
	Metric        string           `json:"metric,omitempty"`
	Links         []PairMatrixLink `json:"links,omitempty"`
	WorstLink     string           `json:"worstLink,omitempty"`
	WorstValue    string           `json:"worstValue,omitempty"`
	BestValue     string           `json:"bestValue,omitempty"`
	SpreadPercent string           `json:"spreadPercent,omitempty"`
	Artifact      *ArtifactRef     `json:"artifact,omitempty"`
}

// PairMatrixNode mirrors v1alpha1.PairMatrixNode.
type PairMatrixNode struct {
	Node       string   `json:"node"`
	FailedWith []string `json:"failedWith,omitempty"`
	PassedWith []string `json:"passedWith,omitempty"`
	Suspect    bool     `json:"suspect,omitempty"`
}

// PairMatrixLink mirrors v1alpha1.PairMatrixLink.
type PairMatrixLink struct {
	Server string `json:"server"`
	Client string `json:"client"`
	Phase  string `json:"phase"`
	Value  string `json:"value,omitempty"`
}

// NewDeliveryID derives the idempotency key for a delivery.
//
// It must be a pure function of what the delivery describes — never of the
// wall clock or a random source — because retries depend on it being stable.
// eventKey distinguishes deliveries within a run: the target phase for a phase
// change, the test name for a test completion, the sequence number for a
// checkpoint.
func NewDeliveryID(runUID string, reason Reason, eventKey string) string {
	sum := sha256.Sum256([]byte(runUID + "\x00" + string(reason) + "\x00" + eventKey))
	// 128 bits is far past collision concerns for a per-run key, and a shorter
	// string keeps logs and receiver-side dedupe tables readable.
	return hex.EncodeToString(sum[:16])
}

// Validate reports whether an envelope is well-formed enough to deliver.
// It is applied before sending: shipping a malformed document to a consumer's
// ingest endpoint is worse than failing locally where the error is visible.
func (e *Envelope) Validate() error {
	if err := e.CheckReadable(); err != nil {
		return err
	}
	switch {
	case e.Version == "":
		return &ValidationError{Field: "version", Reason: "must be set"}
	case e.Version != Version:
		return &ValidationError{Field: "version", Reason: "unknown envelope version " + e.Version}
	case e.DeliveryID == "":
		return &ValidationError{Field: "deliveryId", Reason: "must be set; retries depend on a stable key"}
	case e.Reason == "":
		return &ValidationError{Field: "reason", Reason: "must be set"}
	case e.Run.UID == "":
		return &ValidationError{Field: "run.uid", Reason: "must be set; name alone is not stable identity"}
	case e.SentAt.IsZero():
		return &ValidationError{Field: "sentAt", Reason: "must be set"}
	}
	if e.Progress != nil && e.Progress.PlannedExecutions < 1 {
		return &ValidationError{Field: "progress.plannedExecutions", Reason: "must be at least 1 when progress is present; an absent progress is how an envelope says it was not observed"}
	}
	for i, r := range e.Results {
		for name := range r.Metrics {
			if err := ValidateMetricName(name); err != nil {
				return &ValidationError{
					Field:  "results[" + strconv.Itoa(i) + "].metrics",
					Reason: err.Error(),
				}
			}
		}
	}
	return nil
}

// CheckReadable refuses an envelope from a newer major schema than this build
// understands, and one whose schemaVersion it cannot parse. It is the whole of
// a reader's compatibility check: tolerant of unknown fields, closed on the
// major version.
func (e *Envelope) CheckReadable() error {
	major, err := ParseSchemaMajor(e.SchemaVersion)
	if err != nil {
		return &ValidationError{Field: "schemaVersion", Reason: err.Error()}
	}
	if major > SchemaMajor {
		return &ValidationError{Field: "schemaVersion", Reason: "envelope is schema " + e.SchemaVersion + " but this build understands up to " + SchemaVersion + "; upgrade to read it"}
	}
	return nil
}

// ParseSchemaMajor returns the major of a schemaVersion string, "v<N>" with N
// a positive integer and no leading zero. An empty string is 1: releases that
// predate the field wrote v1 envelopes. Anything else is an error, never a
// guess.
func ParseSchemaMajor(v string) (int, error) {
	if v == "" {
		return 1, nil
	}
	digits, ok := strings.CutPrefix(v, "v")
	if !ok || digits == "" || digits[0] == '0' || strings.TrimLeft(digits, "0123456789") != "" {
		return 0, errors.New("schemaVersion " + strconv.Quote(v) + " is not of the form v<major>")
	}
	n, err := strconv.Atoi(digits)
	if err != nil {
		return 0, errors.New("schemaVersion " + strconv.Quote(v) + " is out of range")
	}
	return n, nil
}

// DecodeEnvelope decodes one envelope the way every reader should: unknown
// fields are ignored, and an envelope from a newer major schema (or with an
// unparseable schemaVersion) is refused rather than half-read.
func DecodeEnvelope(data []byte) (*Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	if err := e.CheckReadable(); err != nil {
		return nil, err
	}
	return &e, nil
}

// ValidationError names the offending field so a failure is actionable from a
// log line alone.
type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string {
	return "invalid envelope: " + e.Field + ": " + e.Reason
}
