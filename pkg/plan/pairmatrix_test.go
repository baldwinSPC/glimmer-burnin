// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func nodes(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("n%02d", i)
	}
	return out
}

// assertWavesDisjoint is the property the whole schedule exists for: within
// one wave, no node is in two pairs, so no node is ever under two link tests.
func assertWavesDisjoint(t *testing.T, pairs []Pair) int {
	t.Helper()
	inWave := map[int]map[string]bool{}
	maxWave := 0
	for _, p := range pairs {
		if p.Server == p.Client {
			t.Fatalf("pair %v joins a node to itself", p)
		}
		if p.Wave < 1 {
			t.Fatalf("pair %v has wave %d; waves are 1-based", p, p.Wave)
		}
		if inWave[p.Wave] == nil {
			inWave[p.Wave] = map[string]bool{}
		}
		for _, n := range []string{p.Server, p.Client} {
			if inWave[p.Wave][n] {
				t.Fatalf("node %s is in two pairs of wave %d: %v", n, p.Wave, pairs)
			}
			inWave[p.Wave][n] = true
		}
		if p.Wave > maxWave {
			maxWave = p.Wave
		}
	}
	for w := 1; w <= maxWave; w++ {
		if len(inWave[w]) == 0 {
			t.Fatalf("wave %d is empty", w)
		}
	}
	return maxWave
}

func key(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return a + "|" + b
}

func TestSchedulePairs_AllPairsCoversEveryPairOnceInOptimalWaves(t *testing.T) {
	for n := 2; n <= 19; n++ {
		targets := nodes(n)
		pairs, err := SchedulePairs(api.PairSchedule{Pattern: api.PairAllPairs}, targets, nil)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if want := n * (n - 1) / 2; len(pairs) != want {
			t.Fatalf("n=%d: %d pairs, want %d", n, len(pairs), want)
		}
		seen := map[string]bool{}
		for _, p := range pairs {
			k := key(p.Server, p.Client)
			if seen[k] {
				t.Fatalf("n=%d: pair %s scheduled twice", n, k)
			}
			seen[k] = true
			// Roles follow target order, never the round a pair fell in.
			if p.Server > p.Client {
				t.Errorf("n=%d: %s serves %s, but the earlier target must serve", n, p.Server, p.Client)
			}
		}
		waves := assertWavesDisjoint(t, pairs)
		want := n - 1
		if n%2 == 1 {
			want = n
		}
		if waves != want {
			t.Errorf("n=%d: %d waves, want %d (the edge-colouring bound)", n, waves, want)
		}
	}
}

func TestSchedulePairs_EighteenTraysIs153PairsIn17Waves(t *testing.T) {
	pairs, err := SchedulePairs(api.PairSchedule{Pattern: api.PairAllPairs}, nodes(18), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 153 || assertWavesDisjoint(t, pairs) != 17 {
		t.Fatalf("18 trays: %d pairs, want 153 in 17 waves", len(pairs))
	}
}

func TestSchedulePairs_Ring(t *testing.T) {
	for _, tc := range []struct{ n, pairs, waves int }{
		{2, 1, 1}, {3, 3, 3}, {4, 4, 2}, {5, 5, 3}, {8, 8, 2}, {9, 9, 3},
	} {
		targets := nodes(tc.n)
		pairs, err := SchedulePairs(api.PairSchedule{Pattern: api.PairRing}, targets, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(pairs) != tc.pairs {
			t.Fatalf("ring n=%d: %d pairs, want %d", tc.n, len(pairs), tc.pairs)
		}
		if w := assertWavesDisjoint(t, pairs); w != tc.waves {
			t.Errorf("ring n=%d: %d waves, want %d", tc.n, w, tc.waves)
		}
		if tc.n > 2 {
			// Every node has exactly two neighbours, and they are its ring neighbours.
			for i := range targets {
				next := targets[(i+1)%tc.n]
				found := false
				for _, p := range pairs {
					if p.Server == targets[i] && p.Client == next {
						found = true
					}
				}
				if !found {
					t.Errorf("ring n=%d: %s -> %s missing", tc.n, targets[i], next)
				}
			}
		}
	}
}

func TestSchedulePairs_BipartiteNeverPairsASideWithItself(t *testing.T) {
	targets := nodes(7)
	labels := map[string]map[string]string{}
	for i, n := range targets {
		side := "a"
		if i >= 3 {
			side = "b"
		}
		labels[n] = map[string]string{"rack": side}
	}
	// n06 matches neither side once relabelled; it must simply not be paired.
	labels["n06"] = map[string]string{"rack": "c"}
	s := api.PairSchedule{Pattern: api.PairBipartite, Left: map[string]string{"rack": "a"}, Right: map[string]string{"rack": "b"}}
	pairs, err := SchedulePairs(s, targets, labels)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 3*3 {
		t.Fatalf("%d pairs, want 9", len(pairs))
	}
	if w := assertWavesDisjoint(t, pairs); w != 3 {
		t.Errorf("%d waves, want max(|L|,|R|)=3", w)
	}
	seen := map[string]bool{}
	for _, p := range pairs {
		if labels[p.Server]["rack"] != "a" || labels[p.Client]["rack"] != "b" {
			t.Errorf("pair %v is not left->right", p)
		}
		seen[key(p.Server, p.Client)] = true
	}
	if len(seen) != 9 {
		t.Errorf("only %d distinct pairs", len(seen))
	}

	// Uneven sides still meet the bound.
	labels["n02"] = map[string]string{"rack": "b"} // L=2, R=4
	pairs, err = SchedulePairs(s, targets, labels)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 8 || assertWavesDisjoint(t, pairs) != 4 {
		t.Errorf("L=2 R=4: %d pairs, want 8 in 4 waves", len(pairs))
	}
}

func TestSchedulePairs_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		s       api.PairSchedule
		targets []string
		labels  map[string]map[string]string
		want    string
	}{
		{"one target", api.PairSchedule{Pattern: api.PairAllPairs}, []string{"a"}, nil, "at least two"},
		{"duplicate", api.PairSchedule{Pattern: api.PairRing}, []string{"a", "b", "a"}, nil, "more than once"},
		{"sides on non-bipartite", api.PairSchedule{Pattern: api.PairAllPairs, Left: map[string]string{"x": "y"}}, []string{"a", "b"}, nil, "only mean something"},
		{"bipartite without sides", api.PairSchedule{Pattern: api.PairBipartite}, []string{"a", "b"}, nil, "both"},
		{"node on both sides", api.PairSchedule{Pattern: api.PairBipartite, Left: map[string]string{"x": "1"}, Right: map[string]string{"y": "1"}},
			[]string{"a", "b"}, map[string]map[string]string{"a": {"x": "1", "y": "1"}}, "both sides"},
		{"empty side", api.PairSchedule{Pattern: api.PairBipartite, Left: map[string]string{"x": "1"}, Right: map[string]string{"x": "2"}},
			[]string{"a", "b"}, map[string]map[string]string{"a": {"x": "1"}, "b": {"x": "1"}}, "each side needs"},
		{"unknown pattern", api.PairSchedule{Pattern: "Star"}, []string{"a", "b"}, nil, "not one this version knows"},
	} {
		_, err := SchedulePairs(tc.s, tc.targets, tc.labels)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one containing %q", tc.name, err, tc.want)
		}
	}
}

func TestExpandPairSchedule(t *testing.T) {
	plain := Test{Name: "ib", Spec: api.BurnInTestSpec{Scope: api.ScopePair}}
	if got, err := ExpandPairSchedule(plain, nodes(2), nil); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], plain) {
		t.Fatalf("a test without a schedule must come back unchanged: %v %v", got, err)
	}

	node := Test{Name: "ib", Spec: api.BurnInTestSpec{Scope: api.ScopeNode, PairSchedule: &api.PairSchedule{Pattern: api.PairRing}}}
	if _, err := ExpandPairSchedule(node, nodes(3), nil); err == nil || !strings.Contains(err.Error(), "Pair test") {
		t.Fatalf("a schedule on a Node test must be refused, got %v", err)
	}

	m := Test{Name: "ib", Required: true, Parent: "ib-src", Axes: map[string]string{"size": "8"},
		Spec: api.BurnInTestSpec{Scope: api.ScopePair, PairSchedule: &api.PairSchedule{Pattern: api.PairAllPairs}}}
	units, err := ExpandPairSchedule(m, nodes(4), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 6 {
		t.Fatalf("%d units, want 6", len(units))
	}
	lastWave := 0
	for k, u := range units {
		if u.Name != fmt.Sprintf("ib-pair-%d", k+1) || u.Matrix != "ib" || !u.Required || u.Parent != "ib-src" || u.Axes["size"] != "8" {
			t.Errorf("unit %d = %+v", k, u)
		}
		if len(u.PairNodes) != 2 {
			t.Errorf("unit %d has endpoints %v", k, u.PairNodes)
		}
		if u.Wave < lastWave {
			t.Errorf("units are not in wave order: %d after %d", u.Wave, lastWave)
		}
		lastWave = u.Wave
	}
	units[0].Axes["size"] = "edited"
	if units[1].Axes["size"] != "8" || m.Axes["size"] != "8" {
		t.Error("units share an axes map; editing one changed another")
	}
}

func TestFoldPairMatrix(t *testing.T) {
	pass, fail, errd := api.RunPassed, api.RunFailed, api.RunError
	for _, tc := range []struct {
		name         string
		outcomes     []PairOutcome
		wantSuspects []string
		wantLinks    []string
	}{
		{
			name: "a node failing with every partner is the suspect, its partners are not",
			outcomes: []PairOutcome{
				{"a", "b", pass, ""}, {"a", "c", pass, ""}, {"a", "d", fail, ""},
				{"b", "c", pass, ""}, {"b", "d", fail, ""}, {"c", "d", fail, ""},
			},
			wantSuspects: []string{"d"},
		},
		{
			name: "one failing link between otherwise healthy nodes condemns neither",
			outcomes: []PairOutcome{
				{"a", "b", fail, ""}, {"a", "c", pass, ""}, {"b", "c", pass, ""},
			},
			wantLinks: []string{"a<->b"},
		},
		{
			name: "failing with its only partner, who passes elsewhere",
			// Bipartite-shaped: d was measured only against a; a passed with b.
			outcomes:     []PairOutcome{{"a", "d", fail, ""}, {"a", "b", pass, ""}},
			wantSuspects: []string{"d"},
		},
		{
			name:      "a lone pair that fails names the link, not either end",
			outcomes:  []PairOutcome{{"a", "b", fail, ""}},
			wantLinks: []string{"a<->b"},
		},
		{
			name: "errored pairs are not evidence either way",
			outcomes: []PairOutcome{
				{"a", "b", errd, ""}, {"a", "c", errd, ""}, {"a", "d", fail, ""}, {"b", "d", pass, ""},
			},
			// a failed with its only MEASURED partner d, but d passed with b.
			wantSuspects: []string{"a"},
		},
		{
			name: "two distinct failing partners is enough even with passes",
			outcomes: []PairOutcome{
				{"a", "b", fail, ""}, {"a", "c", fail, ""}, {"a", "d", pass, ""}, {"b", "c", pass, ""},
			},
			wantSuspects: []string{"a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes, suspects, links := FoldPairMatrix(tc.outcomes)
			if !reflect.DeepEqual(suspects, tc.wantSuspects) {
				t.Errorf("suspects = %v, want %v", suspects, tc.wantSuspects)
			}
			if !reflect.DeepEqual(links, tc.wantLinks) {
				t.Errorf("links = %v, want %v", links, tc.wantLinks)
			}
			for _, n := range nodes {
				want := false
				for _, s := range tc.wantSuspects {
					want = want || s == n.Node
				}
				if n.Suspect != want {
					t.Errorf("node %s suspect = %v, want %v", n.Node, n.Suspect, want)
				}
			}
		})
	}
}

func TestSchedulePairs_RailByRailIsAllPairsPerRailOneRailAtATime(t *testing.T) {
	s := api.PairSchedule{Pattern: api.PairRailByRail, Rails: []string{"r0", "r1"}}
	pairs, err := SchedulePairs(s, nodes(4), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 12 {
		t.Fatalf("%d pairs, want 6 per rail x 2", len(pairs))
	}
	if w := assertWavesDisjoint(t, pairs); w != 6 {
		t.Errorf("%d waves, want 3 per rail, rails sequential", w)
	}
	for _, p := range pairs {
		if (p.Rail == "r0") != (p.Wave <= 3) {
			t.Errorf("pair %+v: rail r1 must not start before every wave of r0", p)
		}
	}

	units, err := ExpandPairSchedule(Test{Name: "ib", Spec: api.BurnInTestSpec{Scope: api.ScopePair, PairSchedule: &s}}, nodes(4), nil)
	if err != nil {
		t.Fatal(err)
	}
	if units[0].Name != "ib-r0-pair-1" || units[6].Name != "ib-r1-pair-1" || units[6].Rail != "r1" || units[6].Axes[RailAxis] != "r1" {
		t.Errorf("units = %+v / %+v", units[0], units[6])
	}

	for _, tc := range []struct {
		name string
		s    api.PairSchedule
		axes map[string]string
		want string
	}{
		{"no rails", api.PairSchedule{Pattern: api.PairRailByRail}, nil, "needs pairSchedule.rails"},
		{"rails on AllPairs", api.PairSchedule{Pattern: api.PairAllPairs, Rails: []string{"a"}}, nil, "only mean something"},
		{"duplicate rail", api.PairSchedule{Pattern: api.PairRailByRail, Rails: []string{"a", "a"}}, nil, "twice"},
		{"bad rail", api.PairSchedule{Pattern: api.PairRailByRail, Rails: []string{"Rail_A"}}, nil, "DNS label"},
		{"axis clash", api.PairSchedule{Pattern: api.PairRailByRail, Rails: []string{"a"}}, map[string]string{"rail": "x"}, "overwrite"},
	} {
		s := tc.s
		_, err := ExpandPairSchedule(Test{Name: "ib", Axes: tc.axes, Spec: api.BurnInTestSpec{Scope: api.ScopePair, PairSchedule: &s}}, nodes(3), nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestMatrixMetricAndWorstLink(t *testing.T) {
	if _, _, ok := MatrixMetric(api.BurnInTestSpec{Thresholds: []api.Threshold{{Metric: "x", Comparison: api.EQ, Value: "0"}}}); ok {
		t.Error("an Equal gate has no direction and must not name a worst link")
	}
	m, higher, ok := MatrixMetric(api.BurnInTestSpec{Thresholds: []api.Threshold{
		{Metric: "x", Comparison: api.EQ, Value: "0"}, {Metric: "latencyUs", Comparison: api.LTE, Value: "3"},
	}})
	if !ok || m != "latencyUs" || higher {
		t.Fatalf("got %q higher=%v ok=%v", m, higher, ok)
	}
	links := []api.PairMatrixLink{
		{Server: "a", Client: "b", Value: "1.5"},
		{Server: "a", Client: "c", Value: "n/a"}, // never read as zero
		{Server: "b", Client: "c", Value: "2.5"},
		{Server: "c", Client: "d", Value: ""},
	}
	w, wv, bv, spread, ok := WorstLink(links, false)
	if !ok || w.Client != "c" || wv != 2.5 || bv != 1.5 || FormatValue(spread) != "66.6667" {
		t.Errorf("lower-is-better: worst %+v %v best %v spread %v", w, wv, bv, spread)
	}
	w, _, _, _, _ = WorstLink(links, true)
	if w.Client != "b" {
		t.Errorf("higher-is-better worst = %+v, want a<->b", w)
	}
	if _, _, _, _, ok := WorstLink(links[3:], true); ok {
		t.Error("no parsable value must report no worst link")
	}
}

func TestMatrixArtifactIsSymmetric(t *testing.T) {
	payload, err := MatrixArtifact(api.PairMatrixSummary{
		Test: "ib", Metric: "bw",
		Links: []api.PairMatrixLink{
			{Server: "a", Client: "b", Phase: api.RunPassed, Value: "99"},
			{Server: "b", Client: "c", Phase: api.RunFailed},
		},
	})
	if err != nil || !strings.HasSuffix(payload, "}\n") {
		t.Fatalf("%q %v", payload, err)
	}
	var doc MatrixDocument
	if err := json.Unmarshal([]byte(payload), &doc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(doc.Nodes, []string{"a", "b", "c"}) {
		t.Fatalf("nodes = %v", doc.Nodes)
	}
	if *doc.Values[0][1] != "99" || *doc.Values[1][0] != "99" || doc.Values[1][2] != nil || doc.Values[0][2] != nil {
		t.Errorf("values = %v", doc.Values)
	}
	if doc.Phases[2][1] != "Failed" || doc.Phases[0][2] != "" {
		t.Errorf("phases = %v", doc.Phases)
	}
}
