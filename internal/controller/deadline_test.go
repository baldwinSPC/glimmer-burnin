package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// One node, one 600s smoke test: 600s of work plus the pod grace (120) and the
// default per-attempt overhead (600).
func TestDefaultRunDeadlineIsDerivedFromThePlan(t *testing.T) {
	smoke := smokeTest("a")
	run := newRun("run1", "acceptance", "n1", "n2")
	p := &plan{Targets: []string{"n1", "n2"}, Tests: []plannedTest{{Name: "a", Spec: smoke.Spec}}}

	per := int64(600 + 120 + 600)
	if got, want := defaultRunDeadline(run, p), time.Duration(2*per)*time.Second; got != want {
		t.Errorf("two nodes: %v, want %v", got, want)
	}

	// Repeats and retries multiply; a custom overhead replaces the default.
	repeats := int32(3)
	smoke.Spec.RepeatCount = &repeats
	p.Tests[0].Spec = smoke.Spec
	run.Spec.RetryOnErrorLimit = int32p(1)
	run.Spec.DeadlineOverheadSeconds = int32p(0)
	if got, want := defaultRunDeadline(run, p), time.Duration(2*3*2*(600+120))*time.Second; got != want {
		t.Errorf("repeats x retries: %v, want %v", got, want)
	}
}

// A run with no deadline of its own that wedges is ended as Error — never
// Failed, never Cancelled — with a Stuck condition and a Warning Event.
func TestWedgedRunWithNoExplicitDeadlineIsEndedAsStuckError(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("first"),
		profile("acceptance", nil, false, testRef("first")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1") // the pod exists and never finishes

	got := h.run("run1")
	if got.Spec.DeadlineSeconds != nil {
		t.Fatal("setup: the run must not carry an explicit deadline")
	}
	if got.Status.EffectiveDeadlineSeconds == nil || *got.Status.EffectiveDeadlineSeconds != 1320 {
		t.Fatalf("status.effectiveDeadlineSeconds = %v, want 1320 pinned at start", got.Status.EffectiveDeadlineSeconds)
	}

	h.nowVal = h.nowVal.Add(21 * time.Minute) // still inside 22 minutes
	h.reconcile("run1")
	if ph := h.run("run1").Status.Phase; ph != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %q inside the default deadline, want Running", ph)
	}

	h.nowVal = h.nowVal.Add(2 * time.Minute)
	h.reconcileUntilSettled("run1")
	got = h.run("run1")
	if got.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", got.Status.Phase)
	}
	if got.Status.Failed != 0 {
		t.Errorf("expiry condemned %d execution(s) as hardware failures", got.Status.Failed)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, burninv1alpha1.ConditionRunStuck)
	if cond == nil || cond.Status != "True" || cond.Reason != burninv1alpha1.ReasonDeadlineExceeded {
		t.Fatalf("Stuck condition = %+v", cond)
	}

	var events corev1.EventList
	if err := h.c.List(context.Background(), &events, client.InNamespace("burnin")); err != nil {
		t.Fatal(err)
	}
	if len(events.Items) != 1 || events.Items[0].Type != corev1.EventTypeWarning ||
		events.Items[0].InvolvedObject.Name != "run1" || events.Items[0].Reason != burninv1alpha1.ReasonDeadlineExceeded {
		t.Errorf("events = %+v, want exactly one Warning DeadlineExceeded on run1", events.Items)
	}
}

// An explicit 0 is the opt-out, and an explicit positive value is used as given
// and reported as the bound in force.
func TestExplicitDeadlineStillWinsAndZeroOptsOut(t *testing.T) {
	zero := newRun("zero", "acceptance", "spark-a")
	zero.Spec.DeadlineSeconds = int32p(0)
	set := newRun("set", "acceptance", "spark-a")
	set.Spec.DeadlineSeconds = int32p(300)
	h := newHarness(t, gb10Node("spark-a"), smokeTest("first"),
		profile("acceptance", nil, false, testRef("first")), zero)
	h.reconcile("zero")
	if e := h.run("zero").Status.EffectiveDeadlineSeconds; e != nil {
		t.Errorf("explicit 0 pinned a deadline of %d", *e)
	}
	if d := runDeadline(h.run("zero")); d != 0 {
		t.Errorf("runDeadline = %v for an explicit 0", d)
	}

	p := &plan{Targets: []string{"spark-a"}}
	pinEffectiveDeadline(set, p)
	if set.Status.EffectiveDeadlineSeconds == nil || *set.Status.EffectiveDeadlineSeconds != 300 {
		t.Errorf("explicit deadline not reported in status: %v", set.Status.EffectiveDeadlineSeconds)
	}
}

// noRunDeadline opts a fixture out of the whole-run bound. For tests that move
// the clock a day to make a POD overdue: that is the pod-level mechanism under
// test, and the run-level default would otherwise end the run first.
func noRunDeadline(run *burninv1alpha1.BurnInRun) *burninv1alpha1.BurnInRun {
	run.Spec.DeadlineSeconds = int32p(0)
	return run
}
