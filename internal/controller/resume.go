package controller

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// ─── Resuming a soak from an earlier run ──────────────────────────────────────
//
// spec.resumeFrom continues the segmented soaks of an earlier, finished run
// instead of burning their completed segments again. See the field's own
// documentation for the rules; this file applies them.
//
// THE IMPORT HAPPENS WHEN THE UNIT'S FIRST POD IS ABOUT TO LAUNCH, after the
// interlock has admitted it, and never earlier. An open result is what
// holdingNodes reads as "this run holds the node", so opening every resumed
// result at run start would hold every target at once and walk straight
// through maxConcurrentNodes.
//
// It is idempotent: it acts only when the unit has no result yet, so a pass
// whose status write is lost imports again, from the same finished run, to the
// same answer.

// resumeSoak opens the unit's result, importing the earlier run's soak when
// spec.resumeFrom names one that qualifies. It does nothing for an unsegmented
// test, for a run that resumes nothing, or once the result exists.
func (r *BurnInRunReconciler) resumeSoak(ctx context.Context, run *burninv1alpha1.BurnInRun, t plannedTest, nodes []string) {
	if run.Spec.ResumeFrom == "" || segmentsRequired(&t.Spec) <= 0 || resultFor(run, t.Name, nodes[0]) != nil {
		return
	}
	res := ensureResult(run, t, nodes)
	prior, why := r.priorSoak(ctx, run, t, nodes)
	if prior == nil {
		res.Message = fmt.Sprintf("spec.resumeFrom %q not applied: %s; the soak starts from segment 1", run.Spec.ResumeFrom, why)
		return
	}
	importSoak(res, prior, run.Spec.ResumeFrom)
}

// priorSoak finds the earlier run's result for this unit, or says why there is
// none to resume.
func (r *BurnInRunReconciler) priorSoak(ctx context.Context, run *burninv1alpha1.BurnInRun, t plannedTest, nodes []string) (*burninv1alpha1.TestResult, string) {
	if run.Spec.ResumeFrom == run.Name {
		return nil, "a run cannot resume itself"
	}
	var prior burninv1alpha1.BurnInRun
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.ResumeFrom}, &prior); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "no such run in this namespace"
		}
		return nil, fmt.Sprintf("it could not be read (%v)", err)
	}
	if !prior.Status.Phase.IsTerminal() {
		return nil, fmt.Sprintf("that run is still %s, and two runs must not burn the same soak", phaseOrPending(prior.Status.Phase))
	}
	for i := range prior.Status.Results {
		res := &prior.Status.Results[i]
		if res.Name != t.Name || !slices.Equal(res.Nodes, nodes) {
			continue
		}
		switch {
		case res.Kind != t.Spec.Kind:
			return nil, fmt.Sprintf("its result is a %s test, not %s", res.Kind, t.Spec.Kind)
		case res.SegmentsRequired != segmentsRequired(&t.Spec) || res.SegmentSeconds != segmentSeconds(&t.Spec):
			return nil, fmt.Sprintf("its soak was %d segment(s) of %ds, not %d of %ds",
				res.SegmentsRequired, res.SegmentSeconds, segmentsRequired(&t.Spec), segmentSeconds(&t.Spec))
		case res.Phase == burninv1alpha1.RunFailed:
			return nil, "that soak FAILED, and a new run does not retract a fault"
		case res.Phase != burninv1alpha1.RunError && res.Phase != burninv1alpha1.RunCancelled:
			return nil, fmt.Sprintf("that soak ended %s, and only one the machinery stopped (Error or Cancelled) is resumed", res.Phase)
		case res.SegmentsCompleted <= 0:
			return nil, "that soak completed no segment"
		}
		return res, ""
	}
	return nil, "it has no result for this test on these nodes"
}

// importSoak carries an earlier soak's progress onto a freshly opened result:
// the segments it completed, the aggregate they folded into, what it declared
// unmeasurable, and its continuity — whose LastLoadEndedAt makes the time
// between the two runs count as a gap in load, which is exactly what it was.
func importSoak(res, prior *burninv1alpha1.TestResult, from string) {
	res.SegmentsCompleted = prior.SegmentsCompleted
	res.AggregatedMetrics = copyMetrics(prior.AggregatedMetrics)
	res.Metrics = res.AggregatedMetrics
	res.Unmeasurable = append([]string(nil), prior.Unmeasurable...)

	c := &burninv1alpha1.SoakContinuity{}
	if prior.Continuity != nil {
		c = prior.Continuity.DeepCopy()
	}
	c.ResumedFrom = from
	if c.SoakStartedAt == nil && prior.StartedAt != nil {
		started := *prior.StartedAt
		c.SoakStartedAt = &started
	}
	if c.LastLoadEndedAt == nil {
		c.LastLoadEndedAt = latestFinish(prior)
	}
	res.Continuity = c
	if tc := prior.ThermalCycle; tc != nil {
		// A thermal cycling soak's record of the cycles it finished. Only the
		// record: the loop itself restarts at a fresh baseline in this run
		// (see thermalHealth), so no stage, baseline or boot ID is carried.
		res.ThermalCycle = &burninv1alpha1.ThermalCycleProgress{
			Stage:           burninv1alpha1.ThermalStageBaseline,
			Cycles:          append([]burninv1alpha1.ThermalCycleRecord(nil), tc.Cycles...),
			CyclesCompleted: tc.CyclesCompleted,
			SwingMinC:       tc.SwingMinC,
		}
	}
	res.Message = fmt.Sprintf("resumed from run %s with %d/%d segment(s) completed", from, res.SegmentsCompleted, res.SegmentsRequired)
}

// latestFinish is the last time any attempt of a result stopped, for a prior
// result recorded before continuity existed.
func latestFinish(res *burninv1alpha1.TestResult) *metav1.Time {
	var last *metav1.Time
	for i := range res.Attempts {
		if f := res.Attempts[i].FinishedAt; f != nil && (last == nil || f.After(last.Time)) {
			last = f.DeepCopy()
		}
	}
	if last == nil && res.FinishedAt != nil {
		last = res.FinishedAt.DeepCopy()
	}
	return last
}

func copyMetrics(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func phaseOrPending(p burninv1alpha1.RunPhase) burninv1alpha1.RunPhase {
	if p == "" {
		return burninv1alpha1.RunPending
	}
	return p
}
