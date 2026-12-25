package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/metrics"
)

func stalledEvents(t *testing.T, h *harness) []corev1.Event {
	t.Helper()
	var list corev1.EventList
	if err := h.c.List(context.Background(), &list, client.InNamespace("burnin")); err != nil {
		t.Fatal(err)
	}
	var out []corev1.Event
	for _, e := range list.Items {
		if e.Reason == "Stalled" {
			out = append(out, e)
		}
	}
	return out
}

// Progress is bumped by a pod changing phase, and a run that then goes quiet
// for the stall window is reported Stalled — a condition, one Warning Event and
// the gauge — while staying Running. Progress clears it.
func TestRunProgressAndStallSignal(t *testing.T) {
	run := newRun("stallrun", "acceptance", "spark-a")
	run.Spec.StallSeconds = int32p(300)
	h := newHarness(t, gb10Node("spark-a"), smokeTest("first"),
		profile("acceptance", nil, false, testRef("first")), run)
	t.Cleanup(func() { metrics.ClearRunStalled("burnin", "stallrun") })

	h.reconcile("stallrun")
	h.reconcile("stallrun") // pod created (Pending)
	got := h.run("stallrun")
	if got.Status.LastProgressTime == nil {
		t.Fatal("status.lastProgressTime unset after the run started a pod")
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, burninv1alpha1.ConditionRunProgressing); c == nil || c.Status != "True" {
		t.Fatalf("Progressing = %+v, want True", c)
	}
	t0 := got.Status.LastProgressTime.Time

	// Quiet but inside the window: not stalled, lastProgressTime unmoved.
	h.nowVal = h.nowVal.Add(200 * time.Second)
	h.reconcile("stallrun")
	got = h.run("stallrun")
	if !got.Status.LastProgressTime.Time.Equal(t0) {
		t.Errorf("lastProgressTime moved without progress: %v -> %v", t0, got.Status.LastProgressTime)
	}
	if meta.IsStatusConditionTrue(got.Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Fatal("Stalled inside the window")
	}

	// Past the window.
	h.nowVal = h.nowVal.Add(200 * time.Second)
	h.reconcile("stallrun")
	got = h.run("stallrun")
	if !meta.IsStatusConditionTrue(got.Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Fatalf("not Stalled after %v of silence: %+v", 400*time.Second, got.Status.Conditions)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, burninv1alpha1.ConditionRunProgressing); c == nil || c.Status != "False" {
		t.Errorf("Progressing = %+v, want False while stalled", c)
	}
	if got.Status.Phase != burninv1alpha1.RunRunning {
		t.Errorf("a stall changed the phase to %q; only the deadline may end a run", got.Status.Phase)
	}
	if v, ok := metrics.RunStalledValue("burnin", "stallrun"); !ok || v != 1 {
		t.Errorf("burnin_run_stalled = %v (present %v), want 1", v, ok)
	}
	h.reconcile("stallrun") // another quiet pass must not repeat the Event
	if n := len(stalledEvents(t, h)); n != 1 {
		t.Errorf("%d Stalled events, want exactly 1 Warning", n)
	} else if e := stalledEvents(t, h)[0]; e.Type != corev1.EventTypeWarning || e.InvolvedObject.Name != "stallrun" {
		t.Errorf("event = %+v", e)
	}

	// The pod starting is progress: it clears the stall and drops the series.
	h.startPod(h.pods("stallrun")["spark-a"])
	h.reconcile("stallrun")
	got = h.run("stallrun")
	if meta.IsStatusConditionTrue(got.Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Error("Stalled still set after a pod changed phase")
	}
	if !got.Status.LastProgressTime.Time.After(t0) {
		t.Error("lastProgressTime not bumped by the pod phase change")
	}
	if _, ok := metrics.RunStalledValue("burnin", "stallrun"); ok {
		t.Error("burnin_run_stalled series still exported after progress resumed")
	}
}

// Unset, the window is derived from the plan and is long enough that a healthy
// attempt cannot trip it; 0 turns it off; a suspended run is never stalled.
func TestStallWindowDefaultOptOutAndSuspend(t *testing.T) {
	smoke := smokeTest("a")
	p := &plan{Targets: []string{"n"}, Tests: []plannedTest{{Name: "a", Spec: smoke.Spec}}}
	run := newRun("r", "acceptance", "n")
	if got, want := stallWindow(run, p), (600+120+600)*time.Second; got != want {
		t.Errorf("derived window = %v, want %v", got, want)
	}
	run.Spec.StallSeconds = int32p(0)
	if got := stallWindow(run, p); got != 0 {
		t.Errorf("explicit 0 = %v, want disabled", got)
	}

	run = newRun("susp", "acceptance", "spark-a")
	run.Spec.StallSeconds = int32p(60)
	run.Spec.Suspend = boolp(true)
	h := newHarness(t, gb10Node("spark-a"), smokeTest("first"),
		profile("acceptance", nil, false, testRef("first")), run)
	h.reconcile("susp")
	h.reconcile("susp")
	h.nowVal = h.nowVal.Add(time.Hour)
	h.reconcile("susp")
	if meta.IsStatusConditionTrue(h.run("susp").Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Error("a suspended run was reported stalled")
	}
}

// The derived stall window is the longest attempt's budget, and that budget
// includes the test's own spec.deadlineGraceSeconds. Sized from the default
// 120 s, a pod legitimately running into a long grace would be reported as
// stalled before it could have finished.
func TestStallWindowUsesThePerTestGrace(t *testing.T) {
	long := smokeTest("long")
	long.Spec.DeadlineGraceSeconds = int32p(3000)
	p := &plan{Targets: []string{"n"}, Tests: []plannedTest{
		{Name: "plain", Spec: smokeTest("plain").Spec}, {Name: "long", Spec: long.Spec},
	}}
	run := newRun("r", "acceptance", "n")
	if got, want := stallWindow(run, p), (600+3000+600)*time.Second; got != want {
		t.Errorf("derived window = %v, want %v (the long test's own grace)", got, want)
	}

	// A grace of 0 is honoured, not replaced by the default.
	long.Spec.DeadlineGraceSeconds = int32p(0)
	p.Tests = []plannedTest{{Name: "long", Spec: long.Spec}}
	if got, want := stallWindow(run, p), (600+0+600)*time.Second; got != want {
		t.Errorf("grace 0: window = %v, want %v", got, want)
	}
}

// The stall window is a signal; the deadline is what ends the run, and ending
// it clears the stalled series.
func TestStalledRunStillEndsAsErrorAtTheDeadline(t *testing.T) {
	run := newRun("both", "acceptance", "spark-a")
	run.Spec.StallSeconds = int32p(60)
	h := newHarness(t, gb10Node("spark-a"), smokeTest("first"),
		profile("acceptance", nil, false, testRef("first")), run)
	t.Cleanup(func() { metrics.ClearRunStalled("burnin", "both") })
	h.reconcile("both")
	h.reconcile("both")
	h.nowVal = h.nowVal.Add(5 * time.Minute)
	h.reconcile("both")
	if !meta.IsStatusConditionTrue(h.run("both").Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Fatal("setup: expected a stall")
	}
	h.nowVal = h.nowVal.Add(time.Hour)
	h.reconcileUntilSettled("both")
	got := h.run("both")
	if got.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", got.Status.Phase)
	}
	if meta.IsStatusConditionTrue(got.Status.Conditions, burninv1alpha1.ConditionRunStalled) {
		t.Error("Stalled left set on a run that already ended")
	}
	h.reconcile("both") // terminal reconcile clears the series
	if _, ok := metrics.RunStalledValue("burnin", "both"); ok {
		t.Error("burnin_run_stalled series left behind for a finished run")
	}
}
