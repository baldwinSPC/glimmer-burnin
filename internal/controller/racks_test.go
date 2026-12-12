package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The operator's flag is the facility's number: a run may tighten it, never
// loosen it, and a run alone can impose limits the operator did not.
func TestRackPolicy_LowerLimitWins(t *testing.T) {
	r := &BurnInRunReconciler{Racks: RackDefaults{MaxConcurrentNodesPerRack: 4, PowerBudgetWatts: 10000}}
	run := &burninv1alpha1.BurnInRun{}

	if p := r.rackPolicyFor(run); p.maxNodes != 4 || p.budget != 10000 || p.key != burninv1alpha1.DefaultRackTopologyKey {
		t.Errorf("operator only: %+v", p)
	}

	tighter, looser := int32(2), int32(8)
	run.Spec.Racks = &burninv1alpha1.RackPolicy{MaxConcurrentNodesPerRack: &tighter, PowerBudgetWatts: int64p(20000)}
	if p := r.rackPolicyFor(run); p.maxNodes != 2 || p.budget != 10000 {
		t.Errorf("run tighter on nodes, looser on power: got %+v, want 2 nodes and the operator's 10000W", p)
	}
	run.Spec.Racks.MaxConcurrentNodesPerRack = &looser
	if p := r.rackPolicyFor(run); p.maxNodes != 4 {
		t.Errorf("a run raised the operator's rack cap to %d", p.maxNodes)
	}

	none := &BurnInRunReconciler{}
	if none.rackPolicyFor(&burninv1alpha1.BurnInRun{}).active() {
		t.Error("no flag and no spec must bound nothing")
	}
	run.Spec.Racks.TopologyKey = "example.com/rack"
	if p := none.rackPolicyFor(run); p.maxNodes != 8 || p.key != "example.com/rack" {
		t.Errorf("run only: %+v", p)
	}
}

// An unknown draw is never guessed: a malformed annotation does not fall back
// to the run default, because somebody tried to say something specific.
func TestRackPolicy_WattsFailClosed(t *testing.T) {
	p := rackPolicy{nodeWatts: 700}
	node := func(ann string, set bool) *corev1.Node {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}
		if set {
			n.Annotations = map[string]string{burninv1alpha1.AnnotationNodePowerWattsKey(): ann}
		}
		return n
	}
	if w, ok := p.wattsOf(node("", false)); !ok || w != 700 {
		t.Errorf("unannotated node: %d %v, want the run default 700", w, ok)
	}
	if w, ok := p.wattsOf(node("1200", true)); !ok || w != 1200 {
		t.Errorf("annotated node: %d %v, want 1200", w, ok)
	}
	for _, bad := range []string{"", "1.2kW", "-5", "0"} {
		if _, ok := p.wattsOf(node(bad, true)); ok {
			t.Errorf("annotation %q accepted as a figure", bad)
		}
	}
	if _, ok := (rackPolicy{}).wattsOf(node("", false)); ok {
		t.Error("no annotation and no default produced a figure")
	}
}

// The gate counts this run's busy nodes and every other owner's holds in the
// rack together, and an unknown foreign draw counts as the whole budget.
func TestWave_RackGateCountsEveryRunInTheRack(t *testing.T) {
	g := &rackGate{
		policy:  rackPolicy{key: "rack", maxNodes: 2},
		rack:    map[string]string{"a": "r1", "b": "r1", "c": "r1", "d": "r2"},
		watts:   map[string]int64{"a": 500, "b": 500, "c": 500, "d": -1},
		foreign: map[string]map[string]bool{"r1": {"a": true}, "r2": {}},
	}
	w := &wave{capNodes: 10, racks: g}

	if !w.admits(map[string]bool{}, []string{"b"}) {
		t.Fatal("one foreign + one new is within a cap of 2")
	}
	if w.admits(map[string]bool{"b": true}, []string{"c"}) {
		t.Fatal("one foreign + one of ours + one new exceeds a cap of 2")
	}
	if g.blocked != "r1" {
		t.Errorf("blocked = %q, want r1", g.blocked)
	}
	if !w.admits(map[string]bool{"b": true}, []string{"b"}) {
		t.Error("a node already held adds no load and must not be gated")
	}
	if !w.admits(map[string]bool{"b": true}, []string{"d"}) {
		t.Error("a node in another rack was gated by r1's load")
	}

	g.policy = rackPolicy{key: "rack", budget: 1200}
	g.blocked = ""
	if !w.admits(map[string]bool{}, []string{"b"}) {
		t.Error("1000W of 1200W was refused")
	}
	if w.admits(map[string]bool{}, []string{"b", "c"}) {
		t.Error("1500W of 1200W was admitted")
	}
	if w.admits(map[string]bool{}, []string{"d"}) {
		t.Error("a node of unknown draw was admitted under a power budget")
	}

	// The run's own cap still applies first, and a nil gate admits on the cap
	// alone.
	if (&wave{capNodes: 1}).admits(map[string]bool{"x": true}, []string{"y"}) {
		t.Error("cap 1 with one node busy admitted a second")
	}
	if !(&wave{capNodes: 1}).admits(map[string]bool{"x": true, "y": true}, []string{"x"}) {
		t.Error("a lowered cap stranded work on a node the run already holds")
	}
}
