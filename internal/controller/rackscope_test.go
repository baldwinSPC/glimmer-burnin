package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The rack verdict is fail-closed: Passed only when every tray passed, Failed
// as soon as one failed, and unjudged when a tray errored, skipped or never
// ran.
func TestRackVerdict_FailClosed(t *testing.T) {
	tray := func(node string, phase burninv1alpha1.RunPhase) burninv1alpha1.RackTray {
		return burninv1alpha1.RackTray{Node: node, Phase: phase}
	}
	P, F, E, S, C, R := burninv1alpha1.RunPassed, burninv1alpha1.RunFailed, burninv1alpha1.RunError,
		burninv1alpha1.RunSkipped, burninv1alpha1.RunCancelled, burninv1alpha1.RunRunning
	cases := []struct {
		name  string
		trays []burninv1alpha1.RackTray
		final bool
		want  burninv1alpha1.RunPhase
	}{
		{"all passed", []burninv1alpha1.RackTray{tray("a", P), tray("b", P)}, false, P},
		{"one failed, one still running", []burninv1alpha1.RackTray{tray("a", F), tray("b", R)}, false, F},
		{"one errored", []burninv1alpha1.RackTray{tray("a", P), tray("b", E)}, false, E},
		{"one skipped is not a pass", []burninv1alpha1.RackTray{tray("a", P), tray("b", S)}, false, E},
		{"one cancelled", []burninv1alpha1.RackTray{tray("a", P), tray("b", C)}, false, C},
		{"nothing yet", []burninv1alpha1.RackTray{tray("a", ""), tray("b", "")}, false, burninv1alpha1.RunPending},
		{"part way", []burninv1alpha1.RackTray{tray("a", P), tray("b", "")}, false, R},
		{"never ran, settled", []burninv1alpha1.RackTray{tray("a", P), tray("b", "")}, true, E},
	}
	for _, c := range cases {
		if got, msg := rackVerdict(c.trays, c.final); got != c.want {
			t.Errorf("%s: phase %s (%s), want %s", c.name, got, msg, c.want)
		}
	}

	_, msg := rackVerdict([]burninv1alpha1.RackTray{
		{Node: "n1", Tray: "07", Phase: F}, {Node: "n2", Phase: P}, {Node: "n3", Phase: E},
	}, false)
	for _, want := range []string{"1 of 3 tray(s) passed", "tray 07 (n1) Failed", "n3 Error"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not contain %q", msg, want)
		}
	}
}

func rackScopeTest(name string) *burninv1alpha1.BurnInTest {
	tst := smokeTest(name)
	tst.Spec.Scope = burninv1alpha1.ScopeRack
	return tst
}

func rackedNode(name, rack, tray string) *corev1.Node {
	n := gb10Node(name)
	if rack != "" {
		n.Labels[burninv1alpha1.DefaultRackTopologyKey] = rack
	}
	if tray != "" {
		n.Labels[burninv1alpha1.LabelTrayKey()] = tray
	}
	return n
}

// A Rack-scope test runs once per tray, keeps each tray's own result, and adds
// one verdict per rack naming the tray that dissented. The run's verdict is
// still decided by the trays.
func TestRackScope_OneVerdictPerRackWithDissent(t *testing.T) {
	h := newHarness(t,
		rackedNode("spark-a", "r1", "01"), rackedNode("spark-b", "r1", "02"), rackedNode("spark-c", "r2", ""),
		profile("p", nil, false, testRef("smoke")),
		rackScopeTest("smoke"),
		withNodeCap(newRun("run1", "p", "spark-a", "spark-b", "spark-c"), 3))

	h.reconcile("run1")
	v := h.run("run1").Status.RackVerdicts
	if len(v) != 2 || v[0].Rack != "r1" || v[1].Rack != "r2" || len(v[0].Trays) != 2 || v[0].Trays[0].Tray != "01" {
		t.Fatalf("pinned rack verdicts = %+v, want r1 (trays 01, 02) and r2 (spark-c)", v)
	}
	if v[0].Phase != burninv1alpha1.RunPending {
		t.Errorf("r1 before anything ran = %s, want Pending", v[0].Phase)
	}

	h.reconcile("run1")
	pods := h.pods("run1")
	if len(pods) != 3 {
		t.Fatalf("pods = %d, want one per tray (3)", len(pods))
	}
	h.finishPod(pods["spark-a"], 0, fp4Stdout, "Completed")
	h.finishPod(pods["spark-b"], 1, fp4Stdout, "Error")
	h.finishPod(pods["spark-c"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if got := len(run.Status.Results); got != 3 {
		t.Errorf("results = %d, want one per tray (3)", got)
	}
	r1, r2 := run.Status.RackVerdicts[0], run.Status.RackVerdicts[1]
	if r1.Phase != burninv1alpha1.RunFailed || !strings.Contains(r1.Message, "tray 02 (spark-b) Failed") {
		t.Errorf("r1 = %s %q, want Failed naming tray 02", r1.Phase, r1.Message)
	}
	if r2.Phase != burninv1alpha1.RunPassed {
		t.Errorf("r2 = %s %q, want Passed", r2.Phase, r2.Message)
	}
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Errorf("run = %s, want Failed: a failed tray fails the run", run.Status.Phase)
	}
	h.assertNoStrandedCordons()
}

// A tray that cannot be placed in a rack is refused at start, before any
// cordon: leaving it out would let its rack pass without it.
func TestRackScope_RefusesATargetWithNoRack(t *testing.T) {
	h := newHarness(t,
		rackedNode("spark-a", "r1", ""), rackedNode("spark-b", "", ""),
		profile("p", nil, false, testRef("smoke")),
		rackScopeTest("smoke"),
		withNodeCap(newRun("run1", "p", "spark-a", "spark-b"), 2))

	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %s, want Error", run.Status.Phase)
	}
	if len(h.allPods("run1")) != 0 || len(h.cordonedNodes()) != 0 {
		t.Error("a refused run created pods or cordoned nodes")
	}
	found := false
	for _, res := range run.Status.Results {
		if strings.Contains(res.Message, "spark-b has no "+burninv1alpha1.DefaultRackTopologyKey) {
			found = true
		}
	}
	if !found {
		t.Errorf("no result names the unracked node: %+v", run.Status.Results)
	}
}
