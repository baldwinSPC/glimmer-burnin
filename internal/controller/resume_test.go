package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// priorRun is a finished run whose soak on spark-a completed two of its three
// segments before ending in `phase`.
func priorRun(h0 time.Time, runPhase, soakPhase burninv1alpha1.RunPhase) *burninv1alpha1.BurnInRun {
	run := newRun("run0", "acceptance", "spark-a")
	started := metav1.NewTime(h0.Add(-3 * time.Hour))
	ended := metav1.NewTime(h0.Add(-time.Hour))
	run.Status.Phase = runPhase
	run.Status.Results = []burninv1alpha1.TestResult{{
		Name: "soak", Kind: burninv1alpha1.KindThermalSoak, Scope: burninv1alpha1.ScopeNode,
		Phase: soakPhase, Nodes: []string{"spark-a"}, StartedAt: &started,
		SegmentsRequired: 3, SegmentsCompleted: 2, SegmentSeconds: 900,
		AggregatedMetrics: map[string]string{"elapsedS": "1800", "gpuTempC": "88.0"},
		Continuity:        &burninv1alpha1.SoakContinuity{LoadSeconds: 1800, LastLoadEndedAt: &ended},
	}}
	return run
}

func resumingRun() *burninv1alpha1.BurnInRun {
	run := newRun("run1", "acceptance", "spark-a")
	run.Spec.ResumeFrom = "run0"
	return run
}

// A soak the machinery stopped on day five continues at day five: the earlier
// run's segments and aggregate are carried, the time between the runs is a gap
// in load, and only the missing segment is burned.
func TestResume_AnErroredSoakContinuesWhereItStopped(t *testing.T) {
	h := newHarness(t)
	h = newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900),
		profile("acceptance", nil, false, testRef("soak")),
		priorRun(h.nowVal, burninv1alpha1.RunError, burninv1alpha1.RunError),
		resumingRun(),
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("run phase = %q, want Passed after the one missing segment: %+v", run.Status.Phase, run.Status.Results)
	}
	res := soakResult(t, run)
	if res.SegmentsCompleted != 3 || len(res.Attempts) != 1 {
		t.Errorf("segmentsCompleted = %d over %d attempt(s), want 3 over 1 — two were carried", res.SegmentsCompleted, len(res.Attempts))
	}
	if got := res.AggregatedMetrics["elapsedS"]; got != "2700" {
		t.Errorf("aggregate elapsedS = %q, want 2700 — 1800 carried plus 900 burned", got)
	}
	if got := res.AggregatedMetrics["gpuTempC"]; got != "88.0" {
		t.Errorf("aggregate gpuTempC = %q, want the earlier run's 88.0 peak to survive the resume", got)
	}
	c := res.Continuity
	if c == nil || c.ResumedFrom != "run0" || c.MaxLoadGapSeconds != 3600 {
		t.Fatalf("continuity = %+v, want ResumedFrom run0 and the hour between runs as the gap", c)
	}
}

// A fault is a verdict, and a new run does not retract it.
func TestResume_AFailedSoakIsNeverResumed(t *testing.T) {
	h := newHarness(t)
	h = newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900),
		profile("acceptance", nil, false, testRef("soak")),
		priorRun(h.nowVal, burninv1alpha1.RunFailed, burninv1alpha1.RunFailed),
		resumingRun(),
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	res := soakResult(t, h.run("run1"))
	if res.SegmentsCompleted != 1 {
		t.Fatalf("segmentsCompleted = %d, want 1 — a failed soak starts over", res.SegmentsCompleted)
	}
	if res.Continuity != nil && res.Continuity.ResumedFrom != "" {
		t.Errorf("resumed from a FAILED soak: %+v", res.Continuity)
	}
}

// Two runs must not burn the same soak at once. (Admission already refuses a
// run whose nodes another live run holds; this is the rule's own half.)
func TestResume_ARunStillInFlightIsNotResumed(t *testing.T) {
	h := newHarness(t)
	h = newHarness(t, priorRun(h.nowVal, burninv1alpha1.RunRunning, burninv1alpha1.RunError))
	bt := soakTest("soak", 2700, 900)
	prior, why := h.r.priorSoak(context.Background(), resumingRun(),
		plannedTest{Name: "soak", Spec: bt.Spec}, []string{"spark-a"})
	if prior != nil || !strings.Contains(why, "still Running") {
		t.Fatalf("prior = %v, why %q — want a refusal naming the live run", prior, why)
	}
}
