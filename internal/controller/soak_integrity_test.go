package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The ways a soak used to come out Passed, or retry its way to Passed, over a
// part that had already been seen to fault. Each test drives the real
// reconciler through the harness, so what is asserted is what a stored result
// says, not what a helper returns.

var xidZero = burninv1alpha1.Threshold{Metric: "xidEvents", Comparison: burninv1alpha1.EQ, Value: "0"}

// ─── A fault counted before an Error ──────────────────────────────────────────

// A segment that counted two Xids and was then killed at its deadline used to
// be an Error: nothing folded, the budget paid for a retry, and the retry could
// come out clean. The Xids happened. The soak is Failed on the spot, with the
// budget unspent and no further segment burned.
func TestSoak_AFaultCountedBeforeAnErrorFailsTheSoak(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(3)
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900, xidZero),
		profile("acceptance", nil, false, testRef("soak")),
		run,
	)

	h.burnSegment("run1", 1, 0, cleanSegment())
	h.burnSegment("run1", 2, 137, thermalSegmentStdout("400", "72.0", "83.0", "2"))
	h.reconcileUntilSettled("run1")

	got := h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("run phase = %q, want Failed (results: %+v)", got.Status.Phase, got.Status.Results)
	}
	res := soakResult(t, got)
	if res.ErrorRetries != 0 {
		t.Errorf("errorRetries = %d, want 0 — a counted fault is not retried away", res.ErrorRetries)
	}
	if pod := h.attemptPod("run1", 3); pod != nil {
		t.Errorf("a retry was launched after the faults were counted: %s", pod.Name)
	}
	if res.SegmentsCompleted != 1 {
		t.Errorf("segmentsCompleted = %d, want 1 — the interrupted segment still did not complete", res.SegmentsCompleted)
	}
	if got := res.InterruptedFaults["xidEvents"]; got != "2" {
		t.Errorf("interruptedFaults xidEvents = %q, want 2", got)
	}
	if _, folded := res.AggregatedMetrics["gpuTempC"]; folded && res.AggregatedMetrics["gpuTempC"] != "71.5" {
		t.Errorf("the interrupted segment's gauges reached the aggregate: %+v", res.AggregatedMetrics)
	}
	if len(res.Violations) != 1 || res.Violations[0].Metric != "xidEvents" {
		t.Errorf("violations = %+v, want the xidEvents gate", res.Violations)
	}
	if !strings.Contains(res.Message, "no retry could retract") {
		t.Errorf("message does not say why the Error became a Fail: %q", res.Message)
	}
}

// Counts below the gate are kept, not dropped, and a later clean segment adds
// to them. One Xid in each of three windows, one of which errored, is three
// Xids against a ceiling of two — even though the clean aggregate says two.
func TestSoak_InterruptedFaultsCountAtTheEnd(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(1)
	ceiling := burninv1alpha1.Threshold{Metric: "xidEvents", Comparison: burninv1alpha1.LTE, Value: "2"}
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 1800, 900, ceiling),
		profile("acceptance", nil, false, testRef("soak")),
		run,
	)

	h.burnSegment("run1", 1, 0, thermalSegmentStdout("900", "71.5", "83.2", "1"))
	h.burnSegment("run1", 2, 137, thermalSegmentStdout("300", "71.5", "83.2", "1"))
	if res := soakResult(t, h.run("run1")); res.Phase != burninv1alpha1.RunRunning || res.ErrorRetries != 1 {
		t.Fatalf("after one interrupted Xid: phase %q, retries %d — want Running and a retry, two is within the gate",
			res.Phase, res.ErrorRetries)
	}
	h.burnSegment("run1", 3, 0, thermalSegmentStdout("900", "71.5", "83.2", "1"))
	h.reconcileUntilSettled("run1")

	got := h.run("run1")
	res := soakResult(t, got)
	if got.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("run phase = %q, want Failed (result: %+v)", got.Status.Phase, res)
	}
	if got := res.AggregatedMetrics["xidEvents"]; got != "2" {
		t.Errorf("aggregate xidEvents = %q, want 2 — the clean windows alone", got)
	}
	if len(res.Violations) != 1 || res.Violations[0].Metric != "xidEvents" {
		t.Errorf("violations = %+v, want the xidEvents ceiling", res.Violations)
	}
}

// An unsegmented test has no aggregate, and its retry re-measures the whole
// window. Faults its errored attempt already counted still settle it.
func TestAnUnsegmentedAttemptsCountedFaultsAreNotRetriedAway(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(3)
	bt := &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "soak"},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:            burninv1alpha1.KindThermalSoak,
			Scope:           burninv1alpha1.ScopeNode,
			DurationSeconds: 900,
			Thresholds:      []burninv1alpha1.Threshold{xidZero},
		},
	}
	h := newHarness(t, gb10Node("spark-a"), bt, profile("acceptance", nil, false, testRef("soak")), run)

	h.burnSegment("run1", 1, 137, thermalSegmentStdout("400", "72.0", "83.0", "1"))
	h.reconcileUntilSettled("run1")

	got := h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("run phase = %q, want Failed (results: %+v)", got.Status.Phase, got.Status.Results)
	}
	if res := soakResult(t, got); res.ErrorRetries != 0 || len(res.Attempts) != 1 {
		t.Errorf("retries %d, attempts %d — want the first attempt to settle it", res.ErrorRetries, len(res.Attempts))
	}
}

// The other direction. An Error with no counted fault, or with counts still
// inside the gate, is retried exactly as before.
func TestAnErrorWithNoCountedFaultIsStillRetried(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(1)
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 1800, 900, xidZero),
		profile("acceptance", nil, false, testRef("soak")),
		run,
	)

	h.burnSegment("run1", 1, 137, thermalSegmentStdout("300", "72.0", "83.0", "0"))
	res := soakResult(t, h.run("run1"))
	if res.Phase != burninv1alpha1.RunRunning || res.ErrorRetries != 1 {
		t.Fatalf("phase %q, retries %d — want a retry, nothing was counted", res.Phase, res.ErrorRetries)
	}
}

// ─── A Skip after the soak has measured ───────────────────────────────────────

// Every GPU drops off the bus after segment one. The next segment's runner sees
// no accelerator and exits 2 — which on its own reads as "does not apply" and
// let the run pass on the segment before. Devices that were measured and then
// disappeared are a hardware failure.
func TestSoak_ASkipAfterMeasuredSegmentsFailsTheSoak(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)

	h.burnSegment("run1", 1, 0, cleanSegment())
	h.burnSegment("run1", 2, 2, "THERMAL_SOAK_SKIP: no accelerator visible to this container\n")
	h.reconcileUntilSettled("run1")

	got := h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("run phase = %q, want Failed (results: %+v)", got.Status.Phase, got.Status.Results)
	}
	res := soakResult(t, got)
	if res.Phase != burninv1alpha1.RunFailed {
		t.Errorf("result phase = %q, want Failed", res.Phase)
	}
	if !strings.HasPrefix(res.Message, "DevicesLostDuringSoak") {
		t.Errorf("message = %q, want it to lead with DevicesLostDuringSoak", res.Message)
	}
	if pod := h.attemptPod("run1", 3); pod != nil {
		t.Errorf("segment 3 was launched after the devices were lost: %s", pod.Name)
	}
}

// A Skip on the FIRST segment, before anything was measured, still means the
// test does not apply.
func TestSoak_ASkipBeforeAnythingWasMeasuredIsStillASkip(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)

	h.burnSegment("run1", 1, 2, "THERMAL_SOAK_SKIP: no accelerator visible to this container\n")
	h.reconcileUntilSettled("run1")

	if res := soakResult(t, h.run("run1")); res.Phase != burninv1alpha1.RunSkipped {
		t.Errorf("result phase = %q, want Skipped (message %q)", res.Phase, res.Message)
	}
}

// ─── A segment that stopped short ─────────────────────────────────────────────

// A runner that exits 0 thirty seconds into a fifteen-minute window has not
// burned a segment. It used to count as one, so a soak of such exits came out
// Passed having burned a fraction of what it claimed.
func TestSoak_AShortSegmentIsInterruptedNotCompleted(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(1)
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 1800, 900),
		profile("acceptance", nil, false, testRef("soak")),
		run,
	)

	h.burnSegment("run1", 1, 0, thermalSegmentStdout("30", "71.5", "83.2", "0"))
	res := soakResult(t, h.run("run1"))
	if res.SegmentsCompleted != 0 {
		t.Errorf("segmentsCompleted = %d, want 0 — 30s of a 900s window is not a segment", res.SegmentsCompleted)
	}
	if len(res.AggregatedMetrics) != 0 {
		t.Errorf("a short segment reached the aggregate: %+v", res.AggregatedMetrics)
	}
	if res.ErrorRetries != 1 || res.Phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase %q, retries %d — want Running on a retry", res.Phase, res.ErrorRetries)
	}
	if a := res.Attempts[0]; a.Phase != burninv1alpha1.RunError || !strings.Contains(a.Message, "interrupted") {
		t.Errorf("attempt 1 = %s %q, want Error and the reason", a.Phase, a.Message)
	}

	// Budget spent: the next short exit settles the soak Error, not Passed.
	h.burnSegment("run1", 2, 0, thermalSegmentStdout("30", "71.5", "83.2", "0"))
	h.reconcileUntilSettled("run1")
	if res := soakResult(t, h.run("run1")); res.Phase != burninv1alpha1.RunError {
		t.Errorf("result phase = %q, want Error", res.Phase)
	}
}

// The floor has slack for start-up and rounding: 95% of the window counts.
func TestShortSegment_TheFloor(t *testing.T) {
	spec := &soakTest("soak", 1800, 900).Spec
	rows := []struct {
		elapsed string
		short   bool
	}{
		{"900", false},
		{"855", false},
		{"854.9", true},
		{"30", true},
		{"NaN", true},
		{"soon", true},
	}
	for _, r := range rows {
		if got, _ := shortSegment(spec, map[string]string{"elapsedS": r.elapsed}); got != r.short {
			t.Errorf("elapsedS=%s: short = %v, want %v", r.elapsed, got, r.short)
		}
	}
	if got, _ := shortSegment(spec, map[string]string{}); got {
		t.Error("an absent elapsedS was judged short — it is the thresholds' to gate")
	}
	unsegmented := &burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindThermalSoak, DurationSeconds: 900}
	if got, _ := shortSegment(unsegmented, map[string]string{"elapsedS": "1"}); got {
		t.Error("an unsegmented test was judged by the segment floor")
	}
}

// A device that was lost mid-segment, in a pod that never reached its final
// report (the runner printed device_lost=1 the moment it happened, then the pod
// was killed), still fails a `deviceLost Equal 0` gate with no retry.
func TestSoak_ALostDeviceInAnErroredSegmentFailsTheSoak(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(3)
	gate := burninv1alpha1.Threshold{Metric: "deviceLost", Comparison: burninv1alpha1.EQ, Value: "0"}
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900, gate),
		profile("acceptance", nil, false, testRef("soak")),
		run,
	)

	h.burnSegment("run1", 1, 0, cleanSegment()+"device_lost=0\n")
	h.burnSegment("run1", 2, 137,
		"fault: device 0: device lost mid-soak after 812 iteration(s): unspecified launch failure; the soak stops at the first fault\ndevice_lost=1\n")
	h.reconcileUntilSettled("run1")

	got := h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("run phase = %q, want Failed (results: %+v)", got.Status.Phase, got.Status.Results)
	}
	res := soakResult(t, got)
	if res.ErrorRetries != 0 || len(res.Violations) != 1 || res.Violations[0].Metric != "deviceLost" {
		t.Errorf("retries %d, violations %+v — want no retry and the deviceLost gate", res.ErrorRetries, res.Violations)
	}
}
