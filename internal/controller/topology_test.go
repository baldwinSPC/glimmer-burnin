package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// topoNode is a racked node with a scale-up domain, rails and feeds; empty
// arguments leave that fact off the node.
func topoNode(name, rack, domain, rails, feeds string) *corev1.Node {
	n := rackedNode(name, rack, "")
	if domain != "" {
		n.Labels[burninv1alpha1.LabelScaleUpDomainKey()] = domain
	}
	n.Annotations = map[string]string{}
	if rails != "" {
		n.Annotations[burninv1alpha1.AnnotationFabricRailsKey()] = rails
	}
	if feeds != "" {
		n.Annotations[burninv1alpha1.AnnotationPowerFeedsKey()] = feeds
	}
	return n
}

func findTopology(vs []burninv1alpha1.TopologyVerdict, kind burninv1alpha1.TopologyKind, name string) *burninv1alpha1.TopologyVerdict {
	for i := range vs {
		if vs[i].Kind == kind && vs[i].Name == name {
			return &vs[i]
		}
	}
	return nil
}

// refusalMessage is every result message of a run, joined.
func refusalMessage(run *burninv1alpha1.BurnInRun) string {
	var parts []string
	for _, r := range run.Status.Results {
		parts = append(parts, r.Message)
	}
	return strings.Join(parts, " | ")
}

// A Rack-scope test's trays roll up per scale-up domain, per rail and per
// feed, by the rack verdict's rule; a tray on two rails or feeds counts in
// each, and a failed tray fails every group it is in.
func TestTopology_RackScopeRollsUpPerDomainRailAndFeed(t *testing.T) {
	h := newHarness(t,
		topoNode("spark-a", "r1", "d1", "rail0, rail1", "A,B"),
		topoNode("spark-b", "r1", "d1", "rail0", "A"),
		topoNode("spark-c", "r1", "d2", "rail1,rail1", "B"),
		profile("p", nil, false, testRef("smoke")),
		rackScopeTest("smoke"),
		withNodeCap(newRun("run1", "p", "spark-a", "spark-b", "spark-c"), 3))

	h.reconcile("run1")
	pinned := h.run("run1").Status.TopologyVerdicts
	var order []string
	for _, v := range pinned {
		order = append(order, string(v.Kind)+"/"+v.Name)
	}
	want := []string{"ScaleUpDomain/d1", "ScaleUpDomain/d2", "FabricRail/rail0", "FabricRail/rail1", "PowerFeed/A", "PowerFeed/B"}
	if !slices.Equal(order, want) {
		t.Fatalf("pinned topology verdicts = %v, want %v", order, want)
	}

	h.reconcile("run1")
	pods := h.pods("run1")
	h.finishPod(pods["spark-a"], 0, fp4Stdout, "Completed")
	h.finishPod(pods["spark-b"], 1, fp4Stdout, "Error")
	h.finishPod(pods["spark-c"], 0, fp4Stdout, "Completed")
	h.reconcileUntilSettled("run1")

	vs := h.run("run1").Status.TopologyVerdicts
	cases := []struct {
		kind  burninv1alpha1.TopologyKind
		name  string
		phase burninv1alpha1.RunPhase
		trays int
	}{
		{burninv1alpha1.TopologyScaleUpDomain, "d1", burninv1alpha1.RunFailed, 2},
		{burninv1alpha1.TopologyScaleUpDomain, "d2", burninv1alpha1.RunPassed, 1},
		{burninv1alpha1.TopologyFabricRail, "rail0", burninv1alpha1.RunFailed, 2},
		{burninv1alpha1.TopologyFabricRail, "rail1", burninv1alpha1.RunPassed, 2},
		{burninv1alpha1.TopologyPowerFeed, "A", burninv1alpha1.RunFailed, 2},
		{burninv1alpha1.TopologyPowerFeed, "B", burninv1alpha1.RunPassed, 2},
	}
	for _, c := range cases {
		v := findTopology(vs, c.kind, c.name)
		if v == nil {
			t.Errorf("no %s verdict for %s", c.kind, c.name)
			continue
		}
		if v.Phase != c.phase || len(v.Trays) != c.trays {
			t.Errorf("%s %s = %s over %d tray(s) (%s), want %s over %d", c.kind, c.name, v.Phase, len(v.Trays), v.Message, c.phase, c.trays)
		}
		if c.phase == burninv1alpha1.RunFailed && !strings.Contains(v.Message, "spark-b Failed") {
			t.Errorf("%s %s message %q does not name spark-b", c.kind, c.name, v.Message)
		}
	}
	h.assertNoStrandedCordons()
}

// Without any domain, rail or feed on the targets there is nothing to roll up.
func TestTopology_NoFactsNoVerdicts(t *testing.T) {
	h := newHarness(t,
		rackedNode("spark-a", "r1", ""),
		profile("p", nil, false, testRef("smoke")),
		rackScopeTest("smoke"),
		newRun("run1", "p", "spark-a"))
	h.reconcile("run1")
	if v := h.run("run1").Status.TopologyVerdicts; v != nil {
		t.Errorf("topology verdicts = %+v, want none", v)
	}
}

// A Rack-scope run that takes only part of a scale-up domain is refused at
// start, naming the member left out, before any pod or cordon.
func TestTopology_RefusesARackRunThatSplitsADomain(t *testing.T) {
	h := newHarness(t,
		topoNode("spark-a", "r1", "d1", "", ""),
		topoNode("spark-b", "r1", "d1", "", ""),
		profile("p", nil, false, testRef("smoke")),
		rackScopeTest("smoke"),
		newRun("run1", "p", "spark-a"))
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %s, want Error", run.Status.Phase)
	}
	if len(h.allPods("run1")) != 0 || len(h.cordonedNodes()) != 0 {
		t.Error("a refused run created pods or cordoned nodes")
	}
	if msg := refusalMessage(run); !strings.Contains(msg, `part of scale-up domain "d1"`) || !strings.Contains(msg, "spark-b") {
		t.Errorf("refusal %q does not name the domain and the member left out", msg)
	}
}

// The same holds at Group scope; at Node and Pair scope part of a domain is
// fine.
func TestTopology_SplitRefusalIsForRackAndGroupOnly(t *testing.T) {
	nodes := func() []*corev1.Node {
		return []*corev1.Node{
			topoNode("spark-a", "", "d1", "", ""), topoNode("spark-b", "", "d1", "", ""), topoNode("spark-c", "", "d1", "", ""),
		}
	}
	t.Run("group", func(t *testing.T) {
		n := nodes()
		h := newHarness(t, n[0], n[1], n[2],
			groupTest("nccl"), profile("p", nil, false, testRef("nccl")),
			groupRun("run1", "p", "spark-a", "spark-b"))
		h.reconcileUntilSettled("run1")
		run := h.run("run1")
		if run.Status.Phase != burninv1alpha1.RunError || !strings.Contains(refusalMessage(run), "spark-c") {
			t.Errorf("group over part of d1 = %s (%s), want Error naming spark-c", run.Status.Phase, refusalMessage(run))
		}
	})
	t.Run("pair", func(t *testing.T) {
		n := nodes()
		h := newHarness(t, n[0], n[1], n[2],
			pairTest("ib"), profile("p", nil, false, testRef("ib")),
			pairRun("run1", "p", "spark-a", "spark-b"))
		h.reconcile("run1")
		h.reconcile("run1")
		if run := h.run("run1"); run.Status.Phase == burninv1alpha1.RunError {
			t.Errorf("pair over part of d1 refused: %s", refusalMessage(run))
		}
	})
	t.Run("node", func(t *testing.T) {
		n := nodes()
		h := newHarness(t, n[0], n[1], n[2],
			smokeTest("smoke"), profile("p", nil, false, testRef("smoke")),
			newRun("run1", "p", "spark-a"))
		h.reconcile("run1")
		h.reconcile("run1")
		if run := h.run("run1"); run.Status.Phase == burninv1alpha1.RunError || len(h.allPods("run1")) == 0 {
			t.Errorf("node run on part of d1 = %s with %d pod(s): %s", run.Status.Phase, len(h.allPods("run1")), refusalMessage(run))
		}
	})
	t.Run("group over the whole domain", func(t *testing.T) {
		n := nodes()
		h := newHarness(t, n[0], n[1], n[2],
			groupTest("nccl"), profile("p", nil, false, testRef("nccl")),
			groupRun("run1", "p", "spark-a", "spark-b", "spark-c"))
		h.reconcile("run1")
		h.reconcile("run1")
		if run := h.run("run1"); run.Status.Phase == burninv1alpha1.RunError {
			t.Errorf("group over all of d1 refused: %s", refusalMessage(run))
		}
	})
}

// scaleUpDomain: Same keeps a Pair or Group inside one domain: refused across
// two, refused when a target has no domain, admitted within one.
func TestTopology_SameScaleUpDomain(t *testing.T) {
	same := func(bt *burninv1alpha1.BurnInTest) *burninv1alpha1.BurnInTest {
		bt.Spec.ScaleUpDomain = burninv1alpha1.ScaleUpDomainSame
		return bt
	}
	cases := []struct {
		name    string
		test    *burninv1alpha1.BurnInTest
		run     *burninv1alpha1.BurnInRun
		a, b    string // domains of spark-a and spark-b
		refusal string // "" means admitted
	}{
		{"pair across domains", same(pairTest("ib")), pairRun("run1", "p", "spark-a", "spark-b"), "d1", "d2",
			"span scale-up domains d1 (spark-a); d2 (spark-b)"},
		{"pair with an unlabelled node", same(pairTest("ib")), pairRun("run1", "p", "spark-a", "spark-b"), "d1", "",
			"spark-b carry no " + burninv1alpha1.LabelScaleUpDomainKey()},
		{"pair within one domain", same(pairTest("ib")), pairRun("run1", "p", "spark-a", "spark-b"), "d1", "d1", ""},
		{"group across domains", same(groupTest("ib")), groupRun("run1", "p", "spark-a", "spark-b"), "d1", "d2",
			"span scale-up domains"},
		{"pair across domains without Same", pairTest("ib"), pairRun("run1", "p", "spark-a", "spark-b"), "d1", "d2", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			objs := []*corev1.Node{topoNode("spark-a", "", c.a, "", ""), topoNode("spark-b", "", c.b, "", "")}
			h := newHarness(t, objs[0], objs[1], c.test, profile("p", nil, false, testRef("ib")), c.run)
			h.reconcile("run1")
			h.reconcile("run1")
			run := h.run("run1")
			if c.refusal == "" {
				if run.Status.Phase == burninv1alpha1.RunError {
					t.Errorf("refused: %s", refusalMessage(run))
				}
				return
			}
			if run.Status.Phase != burninv1alpha1.RunError || !strings.Contains(refusalMessage(run), c.refusal) {
				t.Errorf("phase %s (%s), want Error containing %q", run.Status.Phase, refusalMessage(run), c.refusal)
			}
			if len(h.allPods("run1")) != 0 || len(h.cordonedNodes()) != 0 {
				t.Error("a refused run created pods or cordoned nodes")
			}
		})
	}
}

func TestParseTopologyList(t *testing.T) {
	got := burninv1alpha1.ParseTopologyList(" rail0, ,rail1,rail0 ,")
	if !slices.Equal(got, []string{"rail0", "rail1"}) {
		t.Errorf("ParseTopologyList = %q", got)
	}
	if got := burninv1alpha1.ParseTopologyList(""); got != nil {
		t.Errorf("empty = %q, want nil", got)
	}
}

// The fingerprint controller labels a node's scale-up domain from the
// discovery label it already reads, and never overwrites one already there.
func TestNodeFingerprint_LabelsTheScaleUpDomainFromDiscovery(t *testing.T) {
	const clique = "8d6a6d06-2f2b-4c8e-9a51-0f1b2c3d4e5f.32766"
	withClique := sparkLabels()
	withClique["nvidia.com/gpu.clique"] = clique
	preset := sparkLabels()
	preset["nvidia.com/gpu.clique"] = clique
	preset[burninv1alpha1.LabelScaleUpDomainKey()] = "nvl72-row3-rack7"
	invalid := sparkLabels()
	invalid["nvidia.com/gpu.clique"] = "not a label value!"

	h := newNFPHarness(t,
		nfpNode("derived", withClique), nfpNode("preset", preset),
		nfpNode("invalid", invalid), nfpNode("plain", sparkLabels()))
	for _, n := range []string{"derived", "preset", "invalid", "plain"} {
		h.reconcile(n)
	}
	domainOf := func(name string) string {
		var n corev1.Node
		if err := h.c.Get(context.Background(), types.NamespacedName{Name: name}, &n); err != nil {
			t.Fatal(err)
		}
		return n.Labels[burninv1alpha1.LabelScaleUpDomainKey()]
	}
	if got := domainOf("derived"); got != clique {
		t.Errorf("derived domain = %q, want %q", got, clique)
	}
	if got := domainOf("preset"); got != "nvl72-row3-rack7" {
		t.Errorf("preset domain = %q, want the administrator's value kept", got)
	}
	if got := domainOf("invalid"); got != "" {
		t.Errorf("invalid clique produced domain %q", got)
	}
	if got := domainOf("plain"); got != "" {
		t.Errorf("node with no clique got domain %q", got)
	}

	// Writing the label is not drift: the next pass finds the same identity.
	h.reconcile("derived")
	if c := drifted(h.fingerprint("derived")); c != nil && c.Status == "True" {
		t.Errorf("labelling the domain raised drift: %+v", c)
	}
}
