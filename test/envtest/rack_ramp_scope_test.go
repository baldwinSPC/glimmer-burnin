package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
)

// The rack ramp and Rack scope, against a real apiserver.
//
// The ramp reads ANOTHER run's loaded-since stamp off a Node through the
// uncached reader; Rack scope writes a new status field the CRD schema must
// keep rather than prune.

// The ramp is counted across runs: with the operator's ramp of 1 node per 5
// minutes, a second run in the rack waits — Running, holding nothing, saying
// it is ramping — until the first run's step is 5 minutes old, though the
// first is still at load.
func TestTheRackRampIsCountedAcrossRuns(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	a, b := nodeName(t, "ramp-a"), nodeName(t, "ramp-b")
	newRackNode(t, a, rack, 0)
	newRackNode(t, b, rack, 0)

	create(t,
		customTest(ns, "hold", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.DurationSeconds = 3600 }),
		customTest(ns, "smoke", nil),
		profile(ns, "holding", nil, burninv1alpha1.ProfileTest{TestRef: "hold"}),
		profile(ns, "quick", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "first", "holding", []string{a}, nil),
		runFor(ns, "second", "quick", []string{b}, nil),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.r.Racks = controller.RackDefaults{TopologyKey: rackKey, RampNodes: 1, RampInterval: 5 * time.Minute}
	d.script("hold", script{linger: true})
	d.script("smoke", script{stdout: "miscompares=0\n"})
	holdNode(t, d, "first")
	if v := getNode(t, a).Annotations[burninv1alpha1.AnnotationLoadedSinceKey()]; v == "" {
		t.Fatalf("node %s is held with no %s stamp", a, burninv1alpha1.AnnotationLoadedSinceKey())
	}

	for i := 0; i < 4; i++ {
		res, err := d.reconcile("second")
		if err != nil {
			t.Fatalf("reconcile second %d: %v", i, err)
		}
		if i == 3 && (res.RequeueAfter <= 0 || res.RequeueAfter > 5*time.Minute) {
			t.Errorf("RequeueAfter = %v while ramping, want no later than the step ageing out", res.RequeueAfter)
		}
		d.playKubelet("second")
	}
	second := getRun(t, ns, "second")
	if n := len(d.pods("second")); n != 0 || getNode(t, b).Spec.Unschedulable {
		t.Fatalf("second loaded %s inside the ramp interval (pods=%d)", b, n)
	}
	c := apimeta.FindStatusCondition(second.Status.Conditions, burninv1alpha1.ConditionRackCapacity)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonRackRamping ||
		!strings.Contains(c.Message, rackKey+"="+rack) {
		t.Fatalf("RackCapacity = %+v, want False/RackRamping naming %s=%s", c, rackKey, rack)
	}

	// The first run is still at load; only time lets the second step through.
	d.advanceClock(5*time.Minute + time.Second)
	second = d.run("second", 20)
	if second.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("second phase = %q, want Passed once the step aged out: %s", second.Status.Phase, summarise(second))
	}
	assertFullyReleased(t, second, b)
	if _, ok := getNode(t, b).Annotations[burninv1alpha1.AnnotationLoadedSinceKey()]; ok {
		t.Errorf("node %s kept its loaded-since stamp after release", b)
	}
	if getRun(t, ns, "first").Status.Phase != burninv1alpha1.RunRunning {
		t.Error("the ramp touched the run already at load")
	}
}

// A Rack-scope test is accepted by the CRD, runs once per tray, and its rack
// verdict — Failed, naming the tray that failed — survives the round trip
// through the status subresource. A target with no rack is refused at start.
func TestARackScopeTestFormsOneVerdictPerRack(t *testing.T) {
	ns := newNamespace(t)
	rack := uniqueRack(t)
	a, b, loose := nodeName(t, "tray-a"), nodeName(t, "tray-b"), nodeName(t, "tray-loose")
	newRackNode(t, a, rack, 0)
	newRackNode(t, b, rack, 0)
	newNode(t, loose)
	nb := getNode(t, b)
	nb.Labels[burninv1alpha1.LabelTrayKey()] = "02"
	if err := admin.Update(context.Background(), nb); err != nil {
		t.Fatalf("label tray: %v", err)
	}

	racked := func(r *burninv1alpha1.BurnInRun) {
		r.Spec.MaxConcurrentNodes = int32p(2)
		r.Spec.Racks = &burninv1alpha1.RackPolicy{TopologyKey: rackKey}
	}
	create(t,
		customTest(ns, "tray-smoke", func(bt *burninv1alpha1.BurnInTest) { bt.Spec.Scope = burninv1alpha1.ScopeRack }),
		profile(ns, "rack", nil, burninv1alpha1.ProfileTest{TestRef: "tray-smoke"}),
		runFor(ns, "whole", "rack", []string{a, b}, racked),
	)
	d := newDriver(t, ns)
	d.reconcilerOver(admin)
	d.script("tray-smoke", script{stdout: "miscompares=0\n"})
	d.script("tray-smoke@"+b, script{stdout: "miscompares=3\n", exitCode: 1})

	run := d.run("whole", 20)
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed (tray 02 failed): %s", run.Status.Phase, summarise(run))
	}
	if n := len(run.Status.Results); n != 2 {
		t.Errorf("results = %d, want one per tray: %s", n, summarise(run))
	}
	v := run.Status.RackVerdicts
	if len(v) != 1 || v[0].Rack != rack || v[0].Test != "tray-smoke" || len(v[0].Trays) != 2 {
		t.Fatalf("rackVerdicts = %+v, want one for %s with two trays", v, rack)
	}
	if v[0].Phase != burninv1alpha1.RunFailed || !strings.Contains(v[0].Message, "tray 02 ("+b+") Failed") ||
		!strings.Contains(v[0].Message, "1 of 2 tray(s) passed") {
		t.Errorf("rack verdict = %s %q, want Failed naming tray 02", v[0].Phase, v[0].Message)
	}
	// The passing tray is given back; the failing one is held out of service
	// under the default spec.onFailure (KeepCordoned, #896).
	assertFullyReleased(t, run, a)
	if held := getNode(t, b); !held.Spec.Unschedulable {
		t.Errorf("node %s failed its tray and was released; the default onFailure keeps it cordoned", b)
	} else if _, ok := held.Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; !ok {
		t.Errorf("node %s is cordoned without the failure-hold record", b)
	}

	create(t, runFor(ns, "unracked", "rack", []string{a, loose}, racked))
	unracked := d.run("unracked", 6)
	if unracked.Status.Phase != burninv1alpha1.RunError || len(d.pods("unracked")) != 0 {
		t.Fatalf("unracked = %q with %d pod(s), want Error before any pod: %s",
			unracked.Status.Phase, len(d.pods("unracked")), summarise(unracked))
	}
	if !strings.Contains(summarise(unracked), loose) {
		t.Errorf("the refusal does not name %s: %s", loose, summarise(unracked))
	}
}
