package sink

import (
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// version and commit are stamped into the operator binary at build time:
//
//	-ldflags "-X github.com/baldwinSPC/glimmer-burnin/internal/sink.version=v0.9.1
//	          -X github.com/baldwinSPC/glimmer-burnin/internal/sink.commit=<sha>"
//
// They are build constants, not configuration, which is why they live here
// rather than being threaded through every EnvelopeFor call: the operator's
// identity is the same for every envelope it will ever assemble.
var (
	version = "(devel)"
	commit  = ""
)

// EnvelopeFor builds the delivery document for a run.
//
// reason and eventKey together identify the delivery, and the eventKey must be
// derived from what happened rather than from when it happened: the DeliveryID
// is hashed from it, and a key that moves with the clock would defeat the
// receiver's ability to dedupe a retry. Use PhaseKey, TestKey, or CheckpointKey
// rather than composing one by hand.
func EnvelopeFor(
	run *burninv1alpha1.BurnInRun,
	profile string,
	reason contract.Reason,
	eventKey string,
	now time.Time,
	cluster *contract.ClusterRef,
	baseline bool,
	progress *contract.Progress,
) *contract.Envelope {
	env := &contract.Envelope{
		Version:       contract.Version,
		SchemaVersion: contract.SchemaVersion,
		Baseline:      baseline,
		DeliveryID:    contract.NewDeliveryID(string(run.UID), reason, eventKey),
		Reason:        reason,
		SentAt:        now.UTC(),
		Run: contract.RunRef{
			Namespace: run.Namespace,
			Name:      run.Name,
			UID:       string(run.UID),
			Profile:   profile,
		},
		Producer:    contract.ProducerFromBuild("glimmer-burnin-operator", version, commit),
		Phase:       string(run.Status.Phase),
		Fingerprint: run.Status.Fingerprint,
		Cluster:     cluster,
		Progress:    progress,
		Summary: contract.Summary{
			Passed:  run.Status.Passed,
			Failed:  run.Status.Failed,
			Errored: run.Status.Errored,
			Skipped: run.Status.Skipped,
		},
	}
	// Present only where they mean something, so a consumer can read their
	// presence as a signal rather than checking a sentinel.
	if run.Status.Phase == burninv1alpha1.RunCancelled {
		env.CancelReason = run.Spec.CancelReason
	}
	if reason == contract.ReasonCheckpoint {
		// The sequence is already the event key — it is what makes DeliveryID
		// stable across retries — so it is derived here rather than threaded
		// through another parameter that could disagree with it.
		if n, err := strconv.Atoi(eventKey); err == nil {
			env.CheckpointSequence = n
		}
	}
	for _, r := range run.Status.Results {
		env.Results = append(env.Results, testResult(r))
	}
	for _, st := range run.Status.Stages {
		env.Stages = append(env.Stages, stageResult(st))
	}
	for _, m := range run.Status.PairMatrix {
		env.PairMatrix = append(env.PairMatrix, pairMatrix(m))
	}
	env.ProvisionalThresholds = contract.AnyProvisionalThresholds(env.Results)
	return env
}

func stageResult(st burninv1alpha1.StageResult) contract.StageResult {
	at := func(t *metav1.Time) *time.Time {
		if t == nil {
			return nil
		}
		u := t.Time.UTC()
		return &u
	}
	return contract.StageResult{
		Name:           st.Name,
		Node:           st.Node,
		Phase:          string(st.Phase),
		Tests:          append([]string(nil), st.Tests...),
		WindowSeconds:  st.WindowSeconds,
		OverlapSeconds: st.OverlapSeconds,
		OverlapStart:   at(st.OverlapStartedAt),
		OverlapEnd:     at(st.OverlapEndedAt),
		FinishedAt:     at(st.FinishedAt),
		Message:        st.Message,
	}
}

func pairMatrix(m burninv1alpha1.PairMatrixSummary) contract.PairMatrixSummary {
	out := contract.PairMatrixSummary{
		Test: m.Test, Rail: m.Rail, Pattern: string(m.Pattern),
		Pairs: m.Pairs, Waves: m.Waves, Settled: m.Settled,
		SuspectNodes: m.SuspectNodes, SuspectLinks: m.SuspectLinks,
		Metric: m.Metric, WorstLink: m.WorstLink, WorstValue: m.WorstValue,
		BestValue: m.BestValue, SpreadPercent: m.SpreadPercent,
	}
	for _, n := range m.Nodes {
		out.Nodes = append(out.Nodes, contract.PairMatrixNode{
			Node: n.Node, FailedWith: n.FailedWith, PassedWith: n.PassedWith, Suspect: n.Suspect,
		})
	}
	for _, l := range m.Links {
		out.Links = append(out.Links, contract.PairMatrixLink{
			Server: l.Server, Client: l.Client, Phase: string(l.Phase), Value: l.Value,
		})
	}
	if a := m.Artifact; a != nil {
		out.Artifact = &contract.ArtifactRef{
			Name: a.Name, MediaType: a.MediaType, SizeBytes: a.SizeBytes,
			Digest: a.Digest, ConfigMap: a.ConfigMap, Key: a.Key, Dropped: a.Dropped,
		}
	}
	return out
}

func testResult(r burninv1alpha1.TestResult) contract.TestResult {
	out := contract.TestResult{
		Name:    r.Name,
		Kind:    string(r.Kind),
		Scope:   string(r.Scope),
		Phase:   string(r.Phase),
		Nodes:   r.Nodes,
		Metrics: r.Metrics,
		Message: r.Message,
		// The structured half of the verdict. Message names only the first
		// violation and is frozen there; without these a consumer had to parse
		// English to learn whether a node was implicated, and a run that failed
		// three gates delivered as one sentence about the first.
		Unmeasurable: append([]string(nil), r.Unmeasurable...),
		VariantAxes:  r.VariantAxes,
		// What actually ran, from pod status: the digest a signed verdict names.
		RunnerImages: append([]string(nil), r.RunnerImages...),
	}
	// Present only for a segmented soak, so a consumer reads its absence as "this
	// was one pod" rather than comparing a zero against a sentinel. Keyed on
	// SegmentsRequired, which is the same flag the reconciler branches on — a
	// result carries it if and only if its verdict was rendered over the fold.
	if r.SegmentsRequired > 0 {
		out.Segments = &contract.SegmentSummary{
			Completed:         r.SegmentsCompleted,
			Required:          r.SegmentsRequired,
			SegmentSeconds:    r.SegmentSeconds,
			TruncatedAttempts: r.TruncatedAttempts,
		}
	}
	// The devices DRA allocated, the IMEX channel among them: evidence of
	// what the test ran on, never an input to its verdict.
	for _, a := range r.ClaimAllocations {
		out.ClaimAllocations = append(out.ClaimAllocations, contract.ClaimAllocation{
			Node: a.Node, Claim: a.Claim, Request: a.Request, Driver: a.Driver, Pool: a.Pool, Device: a.Device,
		})
	}
	for _, v := range r.Violations {
		out.Violations = append(out.Violations, contract.Violation{
			Index: v.Index, Metric: v.Metric, Cause: v.Cause, Kind: v.Kind, Reason: v.Reason,
			Provenance: v.Provenance,
		})
	}
	for _, a := range r.Applied {
		out.Applied = append(out.Applied, contract.AppliedGate{
			Index: a.Index, Metric: a.Metric, Comparison: a.Comparison, Value: a.Value,
			Provenance: a.Provenance,
		})
	}
	for _, a := range r.Artifacts {
		// By reference, never by value. A consumer that only wants the verdict
		// is not made to carry a megabyte of dcgmi JSON to get it; one that
		// wants the evidence fetches the named ConfigMap and checks the digest.
		// A ref whose Dropped is set is delivered too — evidence that was
		// refused is itself a fact about the run.
		out.Artifacts = append(out.Artifacts, contract.ArtifactRef{
			Name: a.Name, MediaType: a.MediaType, SizeBytes: a.SizeBytes,
			Digest: a.Digest, ConfigMap: a.ConfigMap, Key: a.Key, Dropped: a.Dropped,
		})
	}
	for _, n := range r.NotEvaluated {
		out.NotEvaluated = append(out.NotEvaluated, contract.NotEvaluated{
			Metric: n.Metric, Reason: n.Reason,
		})
	}
	if r.StartedAt != nil {
		t := r.StartedAt.Time.UTC()
		out.StartedAt = &t
	}
	if r.FinishedAt != nil {
		t := r.FinishedAt.Time.UTC()
		out.FinishedAt = &t
	}
	return out
}

// PhaseKey identifies a phase-change delivery. A run enters each phase once, so
// the phase alone is a stable key.
func PhaseKey(phase burninv1alpha1.RunPhase) string { return string(phase) }

// TestKey identifies a test-completion delivery. Test names are unique within a
// profile, so the name is stable across retries of the same completion.
func TestKey(testName string) string { return testName }

// CheckpointKey identifies the nth checkpoint of a run.
//
// Checkpoints are numbered rather than timestamped precisely so a retry keeps
// its identity: a timestamped key would mint a new DeliveryID on every attempt
// and defeat deduplication, turning a flaky endpoint into a flood of
// near-identical records.
func CheckpointKey(sequence int) string { return strconv.Itoa(sequence) }
