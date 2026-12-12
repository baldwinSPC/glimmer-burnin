package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The bounded half of a run's status.
//
// status.results is per-execution detail and grows with tests × nodes; the
// fields written here are what a reader needs for the SHAPE of the outcome —
// how many nodes, how each node is doing, which executions failed, and whether
// the run is finished and succeeded — and each one is capped so it stays a few
// kilobytes however large the run is. They are derived from status.results and
// status.phase and decide nothing.
//
// They are computed in ONE place, on the way out of every BurnInRun status
// write, rather than at each of the reconciler's write sites: a summary that a
// new write path forgot to refresh would contradict the results beside it, and
// nothing would notice.

const (
	// maxNodeSummaries and maxFailingTests mirror the MaxItems markers on
	// BurnInRunStatus. Writing more than the schema admits would have the
	// apiserver refuse the WHOLE status write, which is a run that cannot record
	// its verdict — so the cap is applied here, never left to the schema.
	maxNodeSummaries = 512
	maxFailingTests  = 32
	// maxFailingTestLen mirrors items:MaxLength on FailingTests.
	maxFailingTestLen = 1024
	// maxStatusMessageLen mirrors MaxLength on TestResult.Message,
	// TestAttempt.Message and BurnInSink's status.lastError. The schema counts
	// characters and the clamp counts bytes, so a clamped string always fits.
	maxStatusMessageLen = 8192
)

// statusMessageTruncated is appended to a clamped message, so a reader can
// tell a cut message from a short one.
const statusMessageTruncated = "… (truncated)"

// Status returns the run's status writer: the client's own, with the bounded
// summary refreshed and the free-form messages clamped on every BurnInRun
// written through it, and a BurnInSink's lastError clamped.
//
// It shadows the embedded client.Client's Status so that every existing
// r.Status().Update(ctx, run) call site gets the summary without being edited,
// and a new one cannot forget it. Any other object passes through untouched.
func (r *BurnInRunReconciler) Status() client.SubResourceWriter {
	return summarizingStatusWriter{SubResourceWriter: r.Client.Status(), r: r}
}

type summarizingStatusWriter struct {
	client.SubResourceWriter
	r *BurnInRunReconciler
}

// Update writes a run's status after prepareRunStatus has written the
// BurnInResult records it settles, refreshed the summary and bounded
// status.results. If a record cannot be written, the status is not.
func (w summarizingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	restore, err := w.prepare(ctx, obj)
	defer restore()
	if err != nil {
		return err
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (w summarizingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	restore, err := w.prepare(ctx, obj)
	defer restore()
	if err != nil {
		return err
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

func (w summarizingStatusWriter) prepare(ctx context.Context, obj client.Object) (func(), error) {
	switch o := obj.(type) {
	case *burninv1alpha1.BurnInRun:
		clampResultMessages(o)
		return w.r.prepareRunStatus(ctx, o)
	case *burninv1alpha1.BurnInSink:
		o.Status.LastError = clampStatusMessage(o.Status.LastError)
	}
	return func() {}, nil
}

// clampResultMessages bounds every free-form message in status.results to the
// schema's MaxLength. A message over the bound would have the apiserver refuse
// the WHOLE status write — a run that cannot record its verdict over a long
// kubelet message — so the bound is applied here, never left to the schema.
// Today's messages are built from parts already capped well below it (pod
// detail, rank summaries); this is the backstop for the next one that is not.
func clampResultMessages(run *burninv1alpha1.BurnInRun) {
	for i := range run.Status.Results {
		clampTestResultMessages(&run.Status.Results[i])
	}
}

// clampTestResultMessages is clampResultMessages for one result, wherever it is
// written: status.results, or a BurnInResult record (whose TestResults carry
// the same MaxLength).
func clampTestResultMessages(res *burninv1alpha1.TestResult) {
	res.Message = clampStatusMessage(res.Message)
	for j := range res.Attempts {
		res.Attempts[j].Message = clampStatusMessage(res.Attempts[j].Message)
	}
}

// clampStatusMessage cuts s on a rune boundary so that, with the marker
// appended, it is at most maxStatusMessageLen bytes.
func clampStatusMessage(s string) string {
	if len(s) <= maxStatusMessageLen {
		return s
	}
	return truncateAtRune(s, maxStatusMessageLen-len(statusMessageTruncated), statusMessageTruncated)
}

// summarize refreshes the bounded summary fields and the Complete/Succeeded
// conditions from status.results and status.phase. It is idempotent: called
// twice on the same status it produces the same fields, and a condition whose
// status did not change keeps its lastTransitionTime.
func summarize(run *burninv1alpha1.BurnInRun, now time.Time) {
	st := &run.Status

	byNode := map[string]*burninv1alpha1.NodeSummary{}
	node := func(name string) *burninv1alpha1.NodeSummary {
		s, ok := byNode[name]
		if !ok {
			s = &burninv1alpha1.NodeSummary{Name: name}
			byNode[name] = s
		}
		return s
	}
	// Targets as found at start. A node with no result yet is still a node
	// the run concerns, and a Nodes column that counted only nodes already
	// reached would read as a smaller run than the one that was asked for.
	for name := range st.PriorUnschedulable {
		node(name)
	}

	var failing []string
	var failingTruncated int32
	for i := range st.Results {
		res := &st.Results[i]
		for _, n := range res.Nodes {
			s := node(n)
			switch res.Phase {
			case burninv1alpha1.RunPassed:
				s.Passed++
			case burninv1alpha1.RunFailed:
				s.Failed++
			case burninv1alpha1.RunError:
				s.Errored++
			case burninv1alpha1.RunSkipped:
				s.Skipped++
			case burninv1alpha1.RunCancelled:
				s.Cancelled++
			default:
				s.Unfinished++
			}
		}
		if res.Phase == burninv1alpha1.RunFailed {
			if len(failing) < maxFailingTests {
				failing = append(failing, failingKey(res))
			} else {
				failingTruncated++
			}
		}
	}

	nodes := make([]burninv1alpha1.NodeSummary, 0, len(byNode))
	for _, s := range byNode {
		nodes = append(nodes, *s)
	}
	// Nodes with something to look at first, so the cap never drops the one an
	// engineer has to go to; then by name, so the order is stable across writes
	// and an unchanged run does not rewrite its status in a new order.
	sort.Slice(nodes, func(i, j int) bool {
		ai, aj := nodes[i].Failed+nodes[i].Errored > 0, nodes[j].Failed+nodes[j].Errored > 0
		if ai != aj {
			return ai
		}
		return nodes[i].Name < nodes[j].Name
	})
	st.NodeCount = int32(len(nodes))
	st.NodeSummariesTruncated = 0
	if len(nodes) > maxNodeSummaries {
		st.NodeSummariesTruncated = int32(len(nodes) - maxNodeSummaries)
		nodes = nodes[:maxNodeSummaries]
	}
	if len(nodes) == 0 {
		nodes = nil
	}
	st.NodeSummaries = nodes
	st.FailingTests = failing
	st.FailingTestsTruncated = failingTruncated

	setCompletionConditions(run, now)
}

// failingKey is the delivery key deliverTestCompleted uses for the same result,
// so a name read off the summary can be matched to a delivered envelope.
func failingKey(res *burninv1alpha1.TestResult) string {
	key := res.Name
	if len(res.Nodes) > 0 {
		key += "/" + strings.Join(res.Nodes, "+")
	}
	if len(key) > maxFailingTestLen {
		key = key[:maxFailingTestLen]
	}
	return key
}

// setCompletionConditions writes Complete and Succeeded from status.phase.
func setCompletionConditions(run *burninv1alpha1.BurnInRun, now time.Time) {
	phase := run.Status.Phase
	if phase == "" {
		// The CRD defaults an unset phase to Pending on the way in; say the same
		// thing here rather than writing a condition with an empty reason, which
		// the apiserver refuses.
		phase = burninv1alpha1.RunPending
	}
	ts := metav1.NewTime(now)
	complete := metav1.Condition{
		Type:               burninv1alpha1.ConditionComplete,
		Status:             metav1.ConditionFalse,
		Reason:             string(phase),
		Message:            "the run has not reached a terminal phase",
		ObservedGeneration: run.Generation,
		LastTransitionTime: ts,
	}
	succeeded := metav1.Condition{
		Type:               burninv1alpha1.ConditionSucceeded,
		Status:             metav1.ConditionUnknown,
		Reason:             string(phase),
		Message:            "the run has not reached a terminal phase",
		ObservedGeneration: run.Generation,
		LastTransitionTime: ts,
	}
	if phase.IsTerminal() {
		tally := fmt.Sprintf("%d passed, %d failed, %d errored, %d skipped",
			run.Status.Passed, run.Status.Failed, run.Status.Errored, run.Status.Skipped)
		complete.Status = metav1.ConditionTrue
		complete.Message = "the run finished " + string(phase) + ": " + tally
		succeeded.Status = metav1.ConditionFalse
		succeeded.Message = "the run finished " + string(phase) + ", not Passed: " + tally
		if phase == burninv1alpha1.RunPassed {
			succeeded.Status = metav1.ConditionTrue
			succeeded.Message = "the run finished Passed: " + tally
		}
	}
	apimeta.SetStatusCondition(&run.Status.Conditions, complete)
	apimeta.SetStatusCondition(&run.Status.Conditions, succeeded)
}
