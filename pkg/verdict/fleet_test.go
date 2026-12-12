package verdict

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"
)

func peers(group string, vals ...string) []PeerValue {
	out := make([]PeerValue, len(vals))
	for i, v := range vals {
		out[i] = PeerValue{Node: group + "-n" + strconv.Itoa(i), Group: group, Value: v}
	}
	return out
}

func byNode(t *testing.T, fs []FleetFinding) map[string]FleetFinding {
	t.Helper()
	m := map[string]FleetFinding{}
	for _, f := range fs {
		m[f.Node] = f
	}
	return m
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Known answer, worked by hand: values 100 101 99 100 102 80. Median 100.
// Absolute deviations 0 1 1 0 2 20, sorted 0 0 1 1 2 20, so MAD = 1 and
// 1.4826*MAD = 1.4826; the 2% floor is 2, so scale = 2. z(80) = -10,
// z(102) = +1, z(99) = -0.5.
func TestEvaluateFleetKnownAnswer(t *testing.T) {
	in := peers("a", "100", "101", "99", "100", "102", "80")
	fs, err := EvaluateFleet(FleetGate{Metric: "gemmTflops", Tail: TailLow}, in)
	if err != nil {
		t.Fatal(err)
	}
	m := byNode(t, fs)
	want := map[string]struct {
		z   float64
		out FleetOutcome
	}{
		"a-n0": {0, FleetInlier}, "a-n1": {0.5, FleetInlier}, "a-n2": {-0.5, FleetInlier},
		"a-n3": {0, FleetInlier}, "a-n4": {1, FleetInlier}, "a-n5": {-10, FleetOutlier},
	}
	for node, w := range want {
		f := m[node]
		if f.Outcome != w.out || f.RobustZ == nil || !approx(*f.RobustZ, w.z) {
			t.Errorf("%s: outcome %s z %v, want %s z %v (%s)", node, f.Outcome, f.RobustZ, w.out, w.z, f.Reason)
		}
		if *f.Median != 100 || *f.MAD != 1 || *f.Scale != 2 || f.Peers != 6 {
			t.Errorf("%s: median %v MAD %v scale %v peers %d, want 100 1 2 6", node, *f.Median, *f.MAD, *f.Scale, f.Peers)
		}
	}
	if !m["a-n5"].Outcome.Failed() || m["a-n0"].Outcome.Failed() || !m["a-n0"].Outcome.Passed() {
		t.Error("Failed/Passed do not follow the outcome")
	}
}

// With the relative floor made negligible the MAD decides: scale = 1.4826,
// so z(80) = -20 / 1.4826.
func TestEvaluateFleetMADScale(t *testing.T) {
	fs, err := EvaluateFleet(FleetGate{Metric: "gemmTflops", Tail: TailLow, MinRelScale: 1e-9},
		peers("a", "100", "101", "99", "100", "102", "80"))
	if err != nil {
		t.Fatal(err)
	}
	f := byNode(t, fs)["a-n5"]
	if !approx(*f.Scale, 1.4826) || !approx(*f.RobustZ, -20/1.4826) || f.Outcome != FleetOutlier {
		t.Errorf("scale %v z %v outcome %s", *f.Scale, *f.RobustZ, f.Outcome)
	}
}

func TestEvaluateFleetTail(t *testing.T) {
	in := peers("a", "100", "101", "99", "100", "102", "80")
	for tail, want := range map[Tail]FleetOutcome{TailLow: FleetOutlier, TailHigh: FleetInlier, TailBoth: FleetOutlier} {
		fs, err := EvaluateFleet(FleetGate{Metric: "m", Tail: tail}, in)
		if err != nil {
			t.Fatal(err)
		}
		if got := byNode(t, fs)["a-n5"].Outcome; got != want {
			t.Errorf("tail %s: node 20%% below its peers is %s, want %s", tail, got, want)
		}
	}
	// And the mirror image: a hot node is a High outlier only.
	hot := peers("a", "70", "71", "69", "70", "70", "90")
	for tail, want := range map[Tail]FleetOutcome{TailLow: FleetInlier, TailHigh: FleetOutlier, TailBoth: FleetOutlier} {
		fs, _ := EvaluateFleet(FleetGate{Metric: "gpuTempC", Tail: tail}, hot)
		if got := byNode(t, fs)["a-n5"].Outcome; got != want {
			t.Errorf("tail %s: hot node is %s, want %s", tail, got, want)
		}
	}
}

// The bound is strict: |z| == MaxRobustZ is inside. Values 93 and six peers
// at 99..101: median 100, MAD 0, scale = 2% of 100 = 2, z(93) = -3.5.
func TestEvaluateFleetBoundaryIsInside(t *testing.T) {
	for v, want := range map[string]FleetOutcome{"93": FleetInlier, "92.9": FleetOutlier} {
		fs, err := EvaluateFleet(FleetGate{Metric: "m", Tail: TailLow}, peers("a", v, "100", "100", "100", "100", "101", "99"))
		if err != nil {
			t.Fatal(err)
		}
		if got := byNode(t, fs)["a-n0"]; got.Outcome != want {
			t.Errorf("value %s: z %v outcome %s, want %s", v, *got.RobustZ, got.Outcome, want)
		}
	}
}

func TestEvaluateFleetFailsClosed(t *testing.T) {
	in := peers("a", "100", "101", "99", "100", "102", "", "NaN", "fast")
	in = append(in, PeerValue{Node: "a-na", Group: "a", Unmeasurable: true})
	fs, err := EvaluateFleet(FleetGate{Metric: "m", Tail: TailLow}, in)
	if err != nil {
		t.Fatal(err)
	}
	m := byNode(t, fs)
	for _, n := range []string{"a-n5", "a-n6", "a-n7"} {
		if m[n].Outcome != FleetMissing || !m[n].Outcome.Failed() {
			t.Errorf("%s: %s, want MISSING and failed (%s)", n, m[n].Outcome, m[n].Reason)
		}
	}
	if o := m["a-na"].Outcome; o != FleetNotEvaluated || o.Passed() || o.Failed() {
		t.Errorf("declared n/a: %s, want NOT_EVALUATED, neither passed nor failed", o)
	}
	// Missing nodes are not peers: five usable values.
	if m["a-n0"].Peers != 5 {
		t.Errorf("peers = %d, want 5: an unusable value must not count", m["a-n0"].Peers)
	}
}

func TestEvaluateFleetInsufficientPeersIsNeverAPass(t *testing.T) {
	fs, err := EvaluateFleet(FleetGate{Metric: "m", Tail: TailBoth}, peers("a", "100", "100", "100", "50"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.Outcome != FleetInsufficientPeers || f.Outcome.Passed() || f.Outcome.Failed() || f.Peers != 4 {
			t.Errorf("%s: %s peers %d", f.Node, f.Outcome, f.Peers)
		}
	}
	// MinPeers 3 lets the same four judge, and the 50 is out.
	fs, _ = EvaluateFleet(FleetGate{Metric: "m", Tail: TailBoth, MinPeers: 3}, peers("a", "100", "100", "100", "50"))
	if got := byNode(t, fs)["a-n3"].Outcome; got != FleetOutlier {
		t.Errorf("with minPeers 3: %s, want OUTLIER", got)
	}
}

// Groups are never compared with each other: a model at half the other's
// throughput is not an outlier, and its own outlier is still found.
func TestEvaluateFleetGroupsAreSeparate(t *testing.T) {
	in := append(peers("big", "100", "101", "99", "100", "102"), peers("small", "50", "50.5", "49.5", "50", "40")...)
	fs, err := EvaluateFleet(FleetGate{Metric: "m", Tail: TailLow}, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		want := FleetInlier
		if f.Node == "small-n4" {
			want = FleetOutlier
		}
		if f.Outcome != want {
			t.Errorf("%s: %s, want %s (%s)", f.Node, f.Outcome, want, f.Reason)
		}
	}
	if fs[0].Group != "big" || fs[len(fs)-1].Group != "small" {
		t.Error("findings are not ordered by group then node")
	}
}

// A fault counter every peer read as exactly zero has no spread and a zero
// median: any nonzero value is infinitely far out, and the finding still
// marshals as JSON.
func TestEvaluateFleetZeroSpreadCounter(t *testing.T) {
	fs, err := EvaluateFleet(FleetGate{Metric: "xidEvents", Tail: TailHigh}, peers("a", "0", "0", "0", "0", "0", "3"))
	if err != nil {
		t.Fatal(err)
	}
	m := byNode(t, fs)
	if f := m["a-n5"]; f.Outcome != FleetOutlier || f.RobustZ != nil {
		t.Errorf("nonzero counter among zeros: %s z %v", f.Outcome, f.RobustZ)
	}
	if f := m["a-n0"]; f.Outcome != FleetInlier || *f.RobustZ != 0 {
		t.Errorf("zero counter: %s", f.Outcome)
	}
	if _, err := json.Marshal(fs); err != nil {
		t.Errorf("findings do not marshal: %v", err)
	}
}

func TestEvaluateFleetRefusesMalformedGates(t *testing.T) {
	in := peers("a", "1", "1", "1", "1", "1")
	for name, g := range map[string]FleetGate{
		"no metric":    {Tail: TailLow},
		"no tail":      {Metric: "m"},
		"bad tail":     {Metric: "m", Tail: "Down"},
		"minPeers 2":   {Metric: "m", Tail: TailLow, MinPeers: 2},
		"negative z":   {Metric: "m", Tail: TailLow, MaxRobustZ: -1},
		"NaN z":        {Metric: "m", Tail: TailLow, MaxRobustZ: math.NaN()},
		"infinite z":   {Metric: "m", Tail: TailLow, MaxRobustZ: math.Inf(1)},
		"negative rel": {Metric: "m", Tail: TailLow, MinRelScale: -0.1},
	} {
		if _, err := EvaluateFleet(g, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	dup := append(peers("a", "1", "1", "1", "1"), PeerValue{Node: "a-n0", Group: "a", Value: "1"})
	if _, err := EvaluateFleet(FleetGate{Metric: "m", Tail: TailLow}, dup); err == nil {
		t.Error("a node appearing twice in a group was judged")
	}
}
