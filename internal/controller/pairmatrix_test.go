package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func matrixTest(name string, s burninv1alpha1.PairSchedule) *burninv1alpha1.BurnInTest {
	t := pairTest(name, burninv1alpha1.Threshold{
		Metric: "bandwidthGbps", Comparison: burninv1alpha1.GTE, Value: "89",
	})
	t.Spec.PairSchedule = &s
	return t
}

// driveMatrix plays the runner for every pair pod the run creates: servers go
// Ready, clients report (badly when the pair touches a node in `bad`), and
// servers then exit. After EVERY pass it asserts the property the waves exist
// for — no node ever carries live pods of two different pairs — and it returns
// the most pairs it saw live at once.
func driveMatrix(t *testing.T, h *harness, bad map[string]bool) int {
	t.Helper()
	p := func() *plan {
		pl, ok, err := loadPlan(h.run("run1"))
		if err != nil || !ok {
			t.Fatalf("no pinned plan: %v", err)
		}
		return pl
	}()
	endpoints := map[string][]string{}
	for _, u := range p.Tests {
		endpoints[u.Name] = u.PairNodes
	}

	maxLive := 0
	for i := 0; i < 400; i++ {
		res := h.reconcile("run1")

		liveByNode := map[string]string{}
		liveTests := map[string]bool{}
		for _, pod := range h.livePods("run1") {
			test, node := pod.Labels[labelTest()], pod.Labels[labelNode()]
			if other, ok := liveByNode[node]; ok && other != test {
				t.Fatalf("node %s carries live pods of two pairs at once (%s and %s)", node, other, test)
			}
			liveByNode[node] = test
			liveTests[test] = true
		}
		if len(liveTests) > maxLive {
			maxLive = len(liveTests)
		}

		for _, pod := range h.livePods("run1") {
			test := pod.Labels[labelTest()]
			switch pod.Labels[labelPairRole()] {
			case pairRoleServer:
				if pod.Status.Phase == "" || pod.Status.Phase == corev1.PodPending {
					h.readyPod(pod)
				}
			case pairRoleClient:
				out := ibClientStdout
				for _, n := range endpoints[test] {
					if bad[n] {
						out = "bw_average=41.2\nIB_WRITE_BW_PASS\n"
					}
				}
				h.finishPod(pod, 0, out, "Completed")
			}
		}
		if !res.Requeue && res.RequeueAfter == 0 && h.run("run1").Status.Phase.IsTerminal() {
			return maxLive
		}
	}
	run := h.run("run1")
	for _, r := range run.Status.Results {
		t.Logf("result %s %v %s %s", r.Name, r.Nodes, r.Phase, r.Message)
	}
	for _, pod := range h.allPods("run1") {
		t.Logf("pod %s %s %s %s", pod.Name, pod.Labels[labelTest()], pod.Labels[labelNode()], pod.Status.Phase)
	}
	t.Logf("phase %s conds %+v", run.Status.Phase, run.Status.Conditions)
	t.Fatal("the matrix did not settle within 400 passes")
	return 0
}

// The issue's headline case in miniature: all-pairs over four nodes is six
// ordinary Pair units in three node-disjoint waves, each wave's two pairs run
// side by side, every pair keeps its own result naming its own two nodes, and
// the one bad node is singled out by the fold without condemning its partners.
func TestPairMatrix_AllPairsRunsDisjointWavesAndFoldsToTheBadNode(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"), gb10Node("spark-c"), gb10Node("spark-d"),
		matrixTest("ib", burninv1alpha1.PairSchedule{Pattern: burninv1alpha1.PairAllPairs}),
		profile("fabric", nil, false, testRef("ib")),
		withNodeCap(newRun("run1", "fabric", "spark-a", "spark-b", "spark-c", "spark-d"), 4),
	)
	h.reconcile("run1") // pin the plan

	pl, _, err := loadPlan(h.run("run1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Tests) != 6 {
		t.Fatalf("plan holds %d units, want 6 pairs", len(pl.Tests))
	}

	maxLive := driveMatrix(t, h, map[string]bool{"spark-d": true})
	if maxLive < 2 {
		t.Errorf("at most %d pair ran at once; a wave's two disjoint pairs should run side by side under cap 4", maxLive)
	}

	run := h.run("run1")
	if len(run.Status.Results) != 6 {
		t.Fatalf("%d results, want one per pair (6)", len(run.Status.Results))
	}
	for _, r := range run.Status.Results {
		if len(r.Nodes) != 2 || r.Scope != burninv1alpha1.ScopePair {
			t.Errorf("result %s: nodes %v scope %s — each pair is an ordinary Pair result", r.Name, r.Nodes, r.Scope)
		}
		touchesD := r.Nodes[0] == "spark-d" || r.Nodes[1] == "spark-d"
		if want := map[bool]burninv1alpha1.RunPhase{true: burninv1alpha1.RunFailed, false: burninv1alpha1.RunPassed}[touchesD]; r.Phase != want {
			t.Errorf("result %s %v = %s, want %s", r.Name, r.Nodes, r.Phase, want)
		}
		if !strings.Contains(r.Message, "LINK") && r.Phase == burninv1alpha1.RunFailed {
			t.Errorf("a failing pair's message no longer says the verdict is about the link: %q", r.Message)
		}
	}
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Errorf("run phase = %s, want Failed — required failing pairs still fail the run", run.Status.Phase)
	}

	if len(run.Status.PairMatrix) != 1 {
		t.Fatalf("pairMatrix = %+v, want one summary", run.Status.PairMatrix)
	}
	m := run.Status.PairMatrix[0]
	if m.Test != "ib" || m.Pattern != burninv1alpha1.PairAllPairs || m.Pairs != 6 || m.Waves != 3 || m.Settled != 6 {
		t.Errorf("summary = %+v", m)
	}
	if len(m.SuspectNodes) != 1 || m.SuspectNodes[0] != "spark-d" {
		t.Errorf("suspects = %v, want only spark-d — its partners each failed with ONE node and passed with others", m.SuspectNodes)
	}
	if len(m.SuspectLinks) != 0 {
		t.Errorf("suspect links = %v, want none: every failure is explained by spark-d", m.SuspectLinks)
	}

	// The comparison: bandwidth is gated >=, so the lowest link is the worst.
	if m.Metric != "bandwidthGbps" || len(m.Links) != 6 || m.WorstValue != "41.2" || m.BestValue != "99.63" ||
		!strings.Contains(m.WorstLink, "spark-d") || m.SpreadPercent == "" {
		t.Errorf("link comparison = metric %q worst %q=%q best %q spread %q links %d",
			m.Metric, m.WorstLink, m.WorstValue, m.BestValue, m.SpreadPercent, len(m.Links))
	}
	// The full matrix is evidence, stored like any artifact once every pair settled.
	a := m.Artifact
	if a == nil || a.Dropped != "" || a.ConfigMap == "" || !strings.HasPrefix(a.Digest, "sha256:") {
		t.Fatalf("matrix artifact = %+v", a)
	}
	var cm corev1.ConfigMap
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: a.ConfigMap}, &cm); err != nil {
		t.Fatalf("artifact ConfigMap: %v", err)
	}
	if body := cm.Data[a.Key]; !strings.Contains(body, `"suspectNodes"`) || !strings.Contains(body, `"values"`) {
		t.Errorf("artifact %s does not hold the matrix: %q", a.Key, body)
	}
	h.assertNoStrandedCordons()
}

// RailByRail: one AllPairs per rail, rails in sequence, each pod told its rail,
// and each rail folded on its own.
func TestPairMatrix_RailByRailFoldsEachRailSeparately(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"), gb10Node("spark-c"),
		matrixTest("ib", burninv1alpha1.PairSchedule{Pattern: burninv1alpha1.PairRailByRail, Rails: []string{"r0", "r1"}}),
		profile("fabric", nil, false, testRef("ib")),
		withNodeCap(newRun("run1", "fabric", "spark-a", "spark-b", "spark-c"), 4),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	for _, pod := range h.livePods("run1") {
		if got := envOf(pod, "BURNIN_VARIANT_RAIL"); got != "r0" {
			t.Errorf("first-wave pod %s has BURNIN_VARIANT_RAIL=%q, want r0", pod.Name, got)
		}
	}
	driveMatrix(t, h, nil)
	run := h.run("run1")
	if len(run.Status.Results) != 6 {
		t.Fatalf("%d results, want 3 pairs x 2 rails", len(run.Status.Results))
	}
	if m := run.Status.PairMatrix; len(m) != 2 || m[0].Rail != "r0" || m[1].Rail != "r1" || m[0].Pairs != 3 || m[1].Waves != 3 {
		t.Fatalf("pairMatrix = %+v, want one summary per rail", m)
	}
	for _, m := range run.Status.PairMatrix {
		if m.Artifact == nil || !strings.Contains(m.Artifact.Key, "pair-matrix-"+m.Rail) {
			t.Errorf("rail %s artifact = %+v", m.Rail, m.Artifact)
		}
	}
}

// At cap 2 a wave's pairs still never overlap a node, and they queue behind
// the interlock rather than over-running it.
func TestPairMatrix_RingRespectsTheInterlock(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"), gb10Node("spark-c"), gb10Node("spark-d"),
		matrixTest("ib", burninv1alpha1.PairSchedule{Pattern: burninv1alpha1.PairRing}),
		profile("fabric", nil, false, testRef("ib")),
		withNodeCap(newRun("run1", "fabric", "spark-a", "spark-b", "spark-c", "spark-d"), 2),
	)
	h.reconcile("run1")
	if maxLive := driveMatrix(t, h, nil); maxLive != 1 {
		t.Errorf("%d pairs live at once under cap 2, want 1", maxLive)
	}
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed || len(run.Status.Results) != 4 {
		t.Fatalf("phase %s with %d results, want Passed with 4", run.Status.Phase, len(run.Status.Results))
	}
	if m := run.Status.PairMatrix; len(m) != 1 || len(m[0].SuspectNodes) != 0 || m[0].Waves != 2 {
		t.Errorf("pairMatrix = %+v", m)
	}
}

// Bipartite sides are read from node labels ONCE, at start, and pinned as
// each pair's endpoints: the left node serves.
func TestPairMatrix_BipartiteSplitsByNodeLabelAtStart(t *testing.T) {
	node := func(name, rack string) *corev1.Node {
		n := gb10Node(name)
		n.Labels["rack"] = rack
		return n
	}
	h := newHarness(t,
		node("spark-a", "1"), node("spark-b", "1"), node("spark-c", "2"), node("spark-d", "2"), node("spark-e", "3"),
		matrixTest("ib", burninv1alpha1.PairSchedule{
			Pattern: burninv1alpha1.PairBipartite,
			Left:    map[string]string{"rack": "1"},
			Right:   map[string]string{"rack": "2"},
		}),
		profile("fabric", nil, false, testRef("ib")),
		withNodeCap(newRun("run1", "fabric", "spark-a", "spark-b", "spark-c", "spark-d", "spark-e"), 4),
	)
	h.reconcile("run1")
	pl, ok, err := loadPlan(h.run("run1"))
	if err != nil || !ok {
		t.Fatalf("no plan: %v", err)
	}
	if len(pl.Tests) != 4 {
		t.Fatalf("%d pairs, want 2x2", len(pl.Tests))
	}
	for _, u := range pl.Tests {
		if !strings.HasPrefix(u.PairNodes[0], "spark-a") && !strings.HasPrefix(u.PairNodes[0], "spark-b") {
			t.Errorf("pair %v is served from the right side", u.PairNodes)
		}
		for _, n := range u.PairNodes {
			if n == "spark-e" {
				t.Errorf("spark-e matches neither side and must not be paired: %v", u.PairNodes)
			}
		}
	}
}

// What did NOT change: a Pair test without a schedule still needs exactly two
// targets, and a schedule on a non-Pair test is refused at start.
func TestPairMatrix_RefusalsAtStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		test *burninv1alpha1.BurnInTest
		want string
	}{
		{"plain pair over three nodes", pairTest("ib"), "pairSchedule"},
		{"RailByRail on a default image", func() *burninv1alpha1.BurnInTest {
			t := matrixTest("ib", burninv1alpha1.PairSchedule{Pattern: burninv1alpha1.PairRailByRail, Rails: []string{"r0"}})
			t.Spec.Runner.Image = ""
			return t
		}(), "BURNIN_VARIANT_RAIL"},
		{"schedule on a Node test", func() *burninv1alpha1.BurnInTest {
			t := matrixTest("ib", burninv1alpha1.PairSchedule{Pattern: burninv1alpha1.PairRing})
			t.Spec.Scope = burninv1alpha1.ScopeNode
			return t
		}(), "no meaning at any other scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"), gb10Node("spark-b"), gb10Node("spark-c"),
				tc.test,
				profile("fabric", nil, false, testRef("ib")),
				withNodeCap(newRun("run1", "fabric", "spark-a", "spark-b", "spark-c"), 3),
			)
			h.reconcileUntilSettled("run1")
			run := h.run("run1")
			if run.Status.Phase != burninv1alpha1.RunError || !strings.Contains(run.Status.Results[0].Message, tc.want) {
				t.Fatalf("phase %s message %q, want Error naming %q", run.Status.Phase, run.Status.Results[0].Message, tc.want)
			}
			if len(h.allPods("run1")) != 0 {
				t.Error("a pod was created for a refused run")
			}
		})
	}
}
