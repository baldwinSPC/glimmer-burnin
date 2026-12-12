package sink

import (
	"strconv"
	"strings"
	"sync"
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
		Version:            contract.Version,
		SchemaVersionMajor: contract.SchemaMajor,
		Baseline:           baseline,
		DeliveryID:         contract.NewDeliveryID(string(run.UID), reason, eventKey),
		Reason:             reason,
		SentAt:             now.UTC(),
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
	applyDelta(env, run)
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

// checkpointSnapshot is a run's metrics as of one checkpoint, keyed by result.
type checkpointSnapshot struct {
	seq     int
	metrics map[string]map[string]string
}

// lastCheckpoint holds, per run UID, the most recent checkpoint this process
// built. It is deliberately in memory: the delta is a convenience, the full
// envelope is always sent, and after an operator restart the first checkpoint
// simply carries no delta. Entries are dropped when the run's terminal
// envelope is built.
var (
	lastCheckpointMu sync.Mutex
	lastCheckpoint   = map[string]checkpointSnapshot{}
)

func resultKey(name string, nodes []string) string {
	return name + "\x00" + strings.Join(nodes, ",")
}

// applyDelta sets env.Delta on a checkpoint from the previous checkpoint this
// process built for the same run, and forgets the run on a terminal envelope.
func applyDelta(env *contract.Envelope, run *burninv1alpha1.BurnInRun) {
	uid := string(run.UID)
	lastCheckpointMu.Lock()
	defer lastCheckpointMu.Unlock()
	if env.Reason != contract.ReasonCheckpoint {
		if env.Reason == contract.ReasonPhaseChanged && isTerminalPhase(run.Status.Phase) {
			delete(lastCheckpoint, uid)
		}
		return
	}
	cur := checkpointSnapshot{seq: env.CheckpointSequence, metrics: map[string]map[string]string{}}
	for _, r := range env.Results {
		cur.metrics[resultKey(r.Name, r.Nodes)] = r.Metrics
	}
	prev, ok := lastCheckpoint[uid]
	// Only a strictly earlier checkpoint is a baseline. A re-build of the same
	// or an earlier sequence cannot be diffed honestly, so it carries none.
	if !ok || prev.seq >= cur.seq {
		if !ok {
			lastCheckpoint[uid] = cur
		}
		return
	}
	lastCheckpoint[uid] = cur
	d := &contract.Delta{SinceSequence: prev.seq, Results: []contract.DeltaResult{}}
	for _, r := range env.Results {
		old := prev.metrics[resultKey(r.Name, r.Nodes)]
		changed := map[string]string{}
		for k, v := range r.Metrics {
			if ov, seen := old[k]; !seen || ov != v {
				changed[k] = v
			}
		}
		if len(changed) > 0 {
			d.Results = append(d.Results, contract.DeltaResult{Name: r.Name, Nodes: r.Nodes, Metrics: changed})
		}
	}
	env.Delta = d
}

func isTerminalPhase(p burninv1alpha1.RunPhase) bool {
	switch p {
	case burninv1alpha1.RunPassed, burninv1alpha1.RunFailed, burninv1alpha1.RunError,
		burninv1alpha1.RunCancelled:
		return true
	}
	return false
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
