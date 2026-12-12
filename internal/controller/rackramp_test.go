package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The more careful ramp wins: fewer nodes per step and the longer interval,
// whichever side said it.
func TestRackPolicy_RampMoreCarefulWins(t *testing.T) {
	r := &BurnInRunReconciler{Racks: RackDefaults{RampNodes: 4, RampInterval: time.Minute}}
	run := &burninv1alpha1.BurnInRun{}
	if p := r.rackPolicyFor(run); p.rampNodes != 4 || p.rampInterval != time.Minute || !p.ramps() || !p.active() {
		t.Fatalf("operator only: %+v", p)
	}

	run.Spec.Racks = &burninv1alpha1.RackPolicy{RampNodesPer: int32p(2), RampIntervalSeconds: int32p(30)}
	if p := r.rackPolicyFor(run); p.rampNodes != 2 || p.rampInterval != time.Minute {
		t.Errorf("run fewer nodes but a shorter step: got %d per %s, want 2 per the operator's 1m0s", p.rampNodes, p.rampInterval)
	}
	run.Spec.Racks = &burninv1alpha1.RackPolicy{RampNodesPer: int32p(8), RampIntervalSeconds: int32p(300)}
	if p := r.rackPolicyFor(run); p.rampNodes != 4 || p.rampInterval != 5*time.Minute {
		t.Errorf("run more nodes but a longer step: got %d per %s, want the operator's 4 per 5m0s", p.rampNodes, p.rampInterval)
	}

	none := &BurnInRunReconciler{}
	if none.rackPolicyFor(&burninv1alpha1.BurnInRun{}).ramps() {
		t.Error("no flag and no spec must not ramp")
	}
}

// A run left with half a ramp is refused at start rather than guessing the
// other half.
func TestCheckRackFit_RefusesHalfARamp(t *testing.T) {
	r := &BurnInRunReconciler{}
	run := &burninv1alpha1.BurnInRun{Spec: burninv1alpha1.BurnInRunSpec{
		Racks: &burninv1alpha1.RackPolicy{RampNodesPer: int32p(2)},
	}}
	err := r.checkRackFit(context.Background(), run, &plan{})
	if err == nil || !strings.Contains(err.Error(), "rampIntervalSeconds") {
		t.Fatalf("half a ramp: err = %v, want a refusal naming the missing half", err)
	}
	if !isConfigError(err) {
		t.Error("half a ramp is misconfiguration and must finalize, not retry")
	}
}

// The ramp counts nodes brought to load within the interval in the rack, by
// any run and by this pass, and says when the next step frees.
func TestRackGate_RampStagesTheRack(t *testing.T) {
	now := time.Unix(1750000000, 0).UTC()
	g := &rackGate{
		policy:  rackPolicy{key: "rack", rampNodes: 2, rampInterval: time.Minute},
		rack:    map[string]string{"old": "r1", "foreign": "r1", "mine": "r1", "a": "r1", "b": "r1", "x": "r2"},
		watts:   map[string]int64{},
		foreign: map[string]map[string]bool{"r1": {"old": true, "foreign": true}, "r2": {}},
		now:     now,
		loadedAt: map[string]time.Time{
			"old":     now.Add(-2 * time.Minute), // at load long enough: not a step
			"foreign": now.Add(-10 * time.Second),
			"mine":    now.Add(-50 * time.Second),
		},
		admitted: map[string]bool{},
	}
	w := &wave{capNodes: 10, racks: g}
	busy := map[string]bool{"mine": true}

	if w.admits(busy, []string{"a"}) {
		t.Fatal("two nodes loaded in the last minute + one new exceeds a ramp of 2 per minute")
	}
	if g.blocked != "r1" || !g.blockedByRamp {
		t.Errorf("blocked = %q byRamp=%v, want r1 by the ramp", g.blocked, g.blockedByRamp)
	}
	if got := g.rampWake(); got != 10*time.Second {
		t.Errorf("rampWake = %s, want 10s (when the step 50s ago ages out)", got)
	}
	if !w.admits(busy, []string{"mine"}) {
		t.Error("a node the run already holds is not a new step")
	}
	if !w.admits(busy, []string{"x"}) {
		t.Error("another rack's ramp was charged for r1's steps")
	}

	// A clean rack: two steps fit, the third in the same pass does not.
	g.loadedAt = map[string]time.Time{}
	g.admitted = map[string]bool{}
	g.blocked, g.blockedByRamp, g.nextStep = "", false, time.Time{}
	if !w.admits(map[string]bool{}, []string{"a"}) || !w.admits(map[string]bool{"a": true}, []string{"b"}) {
		t.Fatal("two steps within a ramp of 2 were refused")
	}
	if w.admits(map[string]bool{"a": true, "b": true}, []string{"mine"}) {
		t.Error("a third node brought to load in one pass passed a ramp of 2")
	}
	if got := g.rampWake(); got != time.Minute {
		t.Errorf("rampWake = %s, want a whole interval after this pass's steps", got)
	}
}

// End to end through the reconciler: an operator ramp of 1 node per 5 minutes
// lets one target of a 2-node run load, holds the second with RackRamping and
// an early wake, and lets it go once the step ages out. The node carries its
// loaded-since stamp while held and loses it on release.
func TestRackRamp_HoldsTheSecondNodeUntilTheStepAgesOut(t *testing.T) {
	a, b := gb10Node("spark-a"), gb10Node("spark-b")
	a.Labels[burninv1alpha1.DefaultRackTopologyKey] = "r1"
	b.Labels[burninv1alpha1.DefaultRackTopologyKey] = "r1"
	h := newHarness(t, a, b,
		profile("p", nil, false, testRef("smoke")),
		smokeTest("smoke"),
		withNodeCap(newRun("run1", "p", "spark-a", "spark-b"), 2))
	h.r.Racks = RackDefaults{RampNodes: 1, RampInterval: 5 * time.Minute}

	h.reconcile("run1") // start
	res := h.reconcile("run1")
	if got := len(h.pods("run1")); got != 1 {
		t.Fatalf("pods after the first pass = %d, want 1 (ramp of 1 per 5m)", got)
	}
	cond := apimeta.FindStatusCondition(h.run("run1").Status.Conditions, burninv1alpha1.ConditionRackCapacity)
	if cond == nil || cond.Reason != burninv1alpha1.ReasonRackRamping {
		t.Fatalf("RackCapacity = %+v, want False/RackRamping", cond)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > waitingPollInterval {
		t.Errorf("requeue = %s, want the waiting poll or sooner", res.RequeueAfter)
	}
	loaded := ""
	for name := range h.pods("run1") {
		loaded = name
	}
	if v := h.node(loaded).Annotations[burninv1alpha1.AnnotationLoadedSinceKey()]; v != h.nowVal.Format(time.RFC3339) {
		t.Errorf("loaded-since on %s = %q, want %s", loaded, v, h.nowVal.Format(time.RFC3339))
	}

	h.nowVal = h.nowVal.Add(5*time.Minute + time.Second)
	h.reconcile("run1")
	if got := len(h.pods("run1")); got != 2 {
		t.Fatalf("pods after the step aged out = %d, want 2", got)
	}

	for _, pod := range h.pods("run1") {
		h.finishPod(pod, 0, fp4Stdout, "Completed")
	}
	h.reconcileUntilSettled("run1")
	for _, n := range []string{"spark-a", "spark-b"} {
		if v, ok := h.node(n).Annotations[burninv1alpha1.AnnotationLoadedSinceKey()]; ok {
			t.Errorf("node %s kept loaded-since %q after release", n, v)
		}
	}
}
