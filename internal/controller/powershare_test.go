package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func sharedTest(stage string, pct int32) plannedTest {
	t := plannedTest{Stage: stage}
	if pct > 0 {
		t.Spec.PowerPercent = &pct
	}
	return t
}

func TestPowerPercent(t *testing.T) {
	cases := []struct {
		name  string
		tests []plannedTest
		want  int
	}{
		{"no tests", nil, 100},
		{"one unset test", []plannedTest{sharedTest("", 0)}, 100},
		{"lone tests count their largest", []plannedTest{sharedTest("", 30), sharedTest("", 55)}, 55},
		{"a stage sums its members", []plannedTest{sharedTest("s", 30), sharedTest("s", 25)}, 55},
		{"a stage beats a larger lone test", []plannedTest{sharedTest("", 50), sharedTest("s", 30), sharedTest("s", 25)}, 55},
		{"a stage caps at 100", []plannedTest{sharedTest("s", 70), sharedTest("s", 60)}, 100},
		{"an unset member is the whole draw", []plannedTest{sharedTest("s", 10), sharedTest("s", 0)}, 100},
		{"an unset lone test is the whole draw", []plannedTest{sharedTest("", 10), sharedTest("", 0)}, 100},
		{"two stages count apart", []plannedTest{sharedTest("a", 20), sharedTest("a", 20), sharedTest("b", 30), sharedTest("b", 15)}, 45},
	}
	for _, c := range cases {
		if got := powerPercent(c.tests); got != c.want {
			t.Errorf("%s: powerPercent = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestScaledWattsAndLoadPercent(t *testing.T) {
	for _, c := range []struct {
		w     int64
		share int
		want  int64
	}{{1000, 100, 1000}, {1000, 40, 400}, {999, 40, 400}, {1000, 0, 1000}, {1000, 150, 1000}, {0, 40, 0}} {
		if got := scaledWatts(c.w, c.share); got != c.want {
			t.Errorf("scaledWatts(%d, %d) = %d, want %d", c.w, c.share, got, c.want)
		}
	}
	stamped := func(v string) *corev1.Node {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{}}}
		if v != "" {
			n.Annotations[burninv1alpha1.AnnotationLoadPercentKey()] = v
		}
		return n
	}
	for v, want := range map[string]int{"": 100, "40": 40, "0": 100, "101": 100, "lots": 100} {
		if got := loadPercentOf(stamped(v)); got != want {
			t.Errorf("loadPercentOf(%q) = %d, want %d", v, got, want)
		}
	}
	if got := loadPercentOf(nil); got != 100 {
		t.Errorf("loadPercentOf(nil) = %d, want 100", got)
	}
	n := stamped("")
	stampLoadPercent(n, 40)
	if loadPercentOf(n) != 40 {
		t.Errorf("stamp 40 reads back as %d", loadPercentOf(n))
	}
	stampLoadPercent(n, 100)
	if _, ok := n.Annotations[burninv1alpha1.AnnotationLoadPercentKey()]; ok {
		t.Error("a whole-draw run left a load-percent stamp")
	}
}

// The ceiling counts a loaded node at its stamp and the launching run's nodes
// at its share; an unreadable draw still admits nothing.
func TestCeilingAdmitsCountsShares(t *testing.T) {
	nodes := map[string]*corev1.Node{}
	for _, n := range []*corev1.Node{
		rackNode("a1", "r1", ""), rackNode("a2", "r1", ""), rackNode("bad", "r1", "lots"),
	} {
		nodes[n.Name] = n
	}
	c := ceiling("watts", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
		s.TopologyKey = "rack"
		s.MaxWatts = i64(1900)
		s.NodeWatts = i64(1500)
	})
	loaded := map[string]bool{"a1": true}
	if ok, _ := ceilingAdmits(c, nodes, loaded, []string{"a2"}, fullShare); ok {
		t.Fatal("1500 W + 1500 W admitted under 1900 W")
	}
	if ok, _ := ceilingAdmits(c, nodes, loaded, []string{"a2"}, 30); ok {
		t.Fatal("an unstamped loaded node counted below its 1500 W: 1500 W + 450 W is over 1900 W")
	}
	nodes["a1"].Annotations = map[string]string{burninv1alpha1.AnnotationLoadPercentKey(): "30"}
	if ok, why := ceilingAdmits(c, nodes, loaded, []string{"a2"}, 30); !ok {
		t.Fatalf("450 W + 450 W refused under 1900 W: %s", why)
	}
	if ok, _ := ceilingAdmits(c, nodes, loaded, []string{"a2"}, fullShare); ok {
		t.Fatal("a whole-draw launch counted below 1500 W: 450 W + 1500 W is over 1900 W")
	}
	if ok, why := ceilingAdmits(c, nodes, map[string]bool{"bad": true}, []string{"a2"}, 1); ok ||
		!strings.Contains(why, "not a non-negative whole number of watts") {
		t.Fatalf("an unreadable draw admitted at a 1%% share: %v %q", ok, why)
	}
}

// The rack budget counts this run's nodes at its share and another owner's
// at that node's stamp; an unknown draw still fails closed.
func TestRackGateFitsCountsShares(t *testing.T) {
	g := &rackGate{
		policy:       rackPolicy{budget: 800},
		watts:        map[string]int64{"a": 600, "b": 600, "c": 600, "u": -1},
		own:          40,
		foreignShare: map[string]int{"c": 100},
	}
	if !g.fits(map[string]bool{"a": true, "b": true}) {
		t.Error("two of this run's 600 W nodes at 40% (480 W) refused under 800 W")
	}
	if g.fits(map[string]bool{"a": true, "c": true}) {
		t.Error("another owner's unstamped 600 W node counted at this run's share")
	}
	if g.fits(map[string]bool{"u": true}) {
		t.Error("a node of unknown draw fitted at a 40% share")
	}
}

// The BurnInPolicy power budget counts the run being admitted at its share.
func TestPolicy_TheFacilityPowerBudgetCountsTheRunsShare(t *testing.T) {
	other := liveRun("tenant-b", "secret-run", "uid-secret")
	other.Spec.Target.NodeNames = []string{"spark-x"}
	facility := &burninv1alpha1.FacilityPolicy{MaxPowerWatts: i64(1200), NodePowerWatts: i64(1000)}
	h := newHarness(t,
		pooledNode("spark-x", "tenant-b"), pooledNode("spark-a", "burnin"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		other,
		newRun("run1", "acceptance", "spark-a"),
	)
	p := facility2policy(facility)
	v, err := h.r.checkFacility(t.Context(), p, h.run("run1"), []string{"spark-a"}, fullShare)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(v.breach, "2000W") {
		t.Fatalf("a whole-draw run taking the room to 2000W of 1200W was not held: %+v", v)
	}
	v, err = h.r.checkFacility(t.Context(), p, h.run("run1"), []string{"spark-a"}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if v.breach != "" || v.refuse != "" {
		t.Fatalf("a run at 20%% (200W) beside 1000W refused under 1200W: %+v", v)
	}
}
