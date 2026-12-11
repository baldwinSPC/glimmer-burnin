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
)

// Status returns the run's status writer: the client's own, with the bounded
// summary refreshed on every BurnInRun written through it.
//
// It shadows the embedded client.Client's Status so that every existing
// r.Status().Update(ctx, run) call site gets the summary without being edited,
// and a new one cannot forget it. Objects other than a BurnInRun (a sink's
// delivery record) pass through untouched.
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
	if run, ok := obj.(*burninv1alpha1.BurnInRun); ok {
		restore, err := w.r.prepareRunStatus(ctx, run)
		defer restore()
		if err != nil {
			return err
		}
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (w summarizingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if run, ok := obj.(*burninv1alpha1.BurnInRun); ok {
		restore, err := w.r.prepareRunStatus(ctx, run)
		defer restore()
		if err != nil {
			return err
		}
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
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
