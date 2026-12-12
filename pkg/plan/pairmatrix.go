// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Pair is one link a PairSchedule measures: Server and Client are target
// names, and Wave is the 1-based wave it runs in.
type Pair struct {
	Server string
	Client string
	Wave   int
	// Rail is the rail this pair measures, for RailByRail; empty otherwise.
	Rail string
}

// SchedulePairs turns a PairSchedule and the run's resolved targets into the
// pairs to measure, grouped into waves in which no node appears twice.
//
// The waves are an EDGE COLOURING of the pattern's graph, and each pattern uses
// a construction that is optimal or within one of it, rather than a greedy
// pass: AllPairs is the round-robin circle method (N-1 waves for even N, N for
// odd — Vizing's bound, met), Ring alternates edges (2 waves, or 3 when an odd
// cycle forces it), and Bipartite is the Latin-square rotation (max(|L|,|R|)
// waves — König's bound, met). Fewer waves is shorter wall clock for the same
// evidence, and a deterministic order means a re-planned run pairs the same
// nodes in the same roles.
//
// labels is each target's node labels; only Bipartite reads it, and a target
// absent from it has none.
func SchedulePairs(s api.PairSchedule, targets []string, labels map[string]map[string]string) ([]Pair, error) {
	if len(targets) < 2 {
		return nil, fmt.Errorf("a %s pair schedule needs at least two target nodes, but the run's target resolved to %d (%v)",
			s.Pattern, len(targets), targets)
	}
	if dup := firstDuplicate(targets); dup != "" {
		return nil, fmt.Errorf("node %q appears in the target list more than once — a link test needs two DISTINCT endpoints, "+
			"and a node paired with itself would measure a loopback, not the fabric", dup)
	}
	if s.Pattern != api.PairRailByRail && len(s.Rails) > 0 {
		return nil, fmt.Errorf("pairSchedule.rails only mean something for pattern %s, and this schedule is %s — "+
			"remove them, or the reader of this profile will believe rails are being measured separately",
			api.PairRailByRail, s.Pattern)
	}
	if s.Pattern != api.PairBipartite && (len(s.Left) > 0 || len(s.Right) > 0) {
		return nil, fmt.Errorf("pairSchedule.left/right only mean something for pattern %s, and this schedule is %s — "+
			"remove them, or the reader of this profile will believe a partition is in force that is not",
			api.PairBipartite, s.Pattern)
	}
	switch s.Pattern {
	case api.PairAllPairs:
		return allPairs(targets), nil
	case api.PairRing:
		return ring(targets), nil
	case api.PairBipartite:
		return bipartite(s, targets, labels)
	case api.PairRailByRail:
		return railByRail(s, targets)
	}
	return nil, fmt.Errorf("pair schedule pattern %q is not one this version knows (AllPairs, Ring, Bipartite, RailByRail)", s.Pattern)
}

// allPairs is the circle method: fix the first node, rotate the rest one place
// per round, pair position i with position m-1-i. An odd count gets a "bye"
// slot, and whoever draws it sits that wave out.
func allPairs(targets []string) []Pair {
	index := indexOf(targets)
	arr := append([]string(nil), targets...)
	if len(arr)%2 == 1 {
		arr = append(arr, "")
	}
	m := len(arr)
	var out []Pair
	for round := 0; round < m-1; round++ {
		for i := 0; i < m/2; i++ {
			a, b := arr[i], arr[m-1-i]
			if a == "" || b == "" {
				continue
			}
			// The earlier target serves, so roles are a function of the target
			// order alone and do not depend on which round a pair fell in.
			if index[b] < index[a] {
				a, b = b, a
			}
			out = append(out, Pair{Server: a, Client: b, Wave: round + 1})
		}
		// Rotate arr[1:] right by one.
		last := arr[m-1]
		copy(arr[2:], arr[1:m-1])
		arr[1] = last
	}
	return out
}

// ring pairs each target with the next, and the last with the first. Edge i
// joins targets i and i+1; even edges take wave 1 and odd edges wave 2, and on
// an odd cycle the closing edge needs a third.
func ring(targets []string) []Pair {
	n := len(targets)
	if n == 2 {
		return []Pair{{Server: targets[0], Client: targets[1], Wave: 1}}
	}
	out := make([]Pair, 0, n)
	for i := 0; i < n; i++ {
		wave := 1 + i%2
		if n%2 == 1 && i == n-1 {
			wave = 3
		}
		out = append(out, Pair{Server: targets[i], Client: targets[(i+1)%n], Wave: wave})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Wave < out[b].Wave })
	return out
}

// railByRail is AllPairs once per rail, the rails one after another: rail r's
// waves follow every wave of rail r-1. Running two rails of one node at once
// would be two link tests on one node, which the waves exist to rule out.
func railByRail(s api.PairSchedule, targets []string) ([]Pair, error) {
	if len(s.Rails) == 0 {
		return nil, fmt.Errorf("a %s pair schedule needs pairSchedule.rails — the labels of the rails to measure, "+
			"which the runner receives as BURNIN_VARIANT_RAIL", api.PairRailByRail)
	}
	seen := map[string]bool{}
	for _, r := range s.Rails {
		if !railName.MatchString(r) || len(r) > 20 {
			return nil, fmt.Errorf("rail %q is not a lowercase DNS label of at most 20 characters — it becomes part of "+
				"result names and artifact keys", r)
		}
		if seen[r] {
			return nil, fmt.Errorf("rail %q is listed twice — the second would overwrite the first's results", r)
		}
		seen[r] = true
	}
	base := allPairs(targets)
	perRail := 0
	for _, p := range base {
		if p.Wave > perRail {
			perRail = p.Wave
		}
	}
	out := make([]Pair, 0, len(base)*len(s.Rails))
	for i, r := range s.Rails {
		for _, p := range base {
			p.Wave += i * perRail
			p.Rail = r
			out = append(out, p)
		}
	}
	return out, nil
}

var railName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// RailAxis is the variant axis a RailByRail pair carries its rail under, and so
// the environment variable the runner reads it from (BURNIN_VARIANT_RAIL).
const RailAxis = "rail"

func bipartite(s api.PairSchedule, targets []string, labels map[string]map[string]string) ([]Pair, error) {
	if len(s.Left) == 0 || len(s.Right) == 0 {
		return nil, fmt.Errorf("a %s pair schedule needs both pairSchedule.left and pairSchedule.right label selectors — "+
			"an empty selector matches every node, and both sides matching everything is not a partition",
			api.PairBipartite)
	}
	var left, right []string
	for _, n := range targets {
		l, r := matches(labels[n], s.Left), matches(labels[n], s.Right)
		if l && r {
			return nil, fmt.Errorf("node %q matches both pairSchedule.left %v and pairSchedule.right %v — a node on both "+
				"sides of a bipartite schedule would be paired with its own side, which is what the partition exists to rule out",
				n, s.Left, s.Right)
		}
		switch {
		case l:
			left = append(left, n)
		case r:
			right = append(right, n)
		}
	}
	if len(left) == 0 || len(right) == 0 {
		return nil, fmt.Errorf("the %s pair schedule's sides resolved to %d left node(s) %v and %d right node(s) %v among "+
			"the run's targets %v — each side needs at least one, or no link is measured at all",
			api.PairBipartite, len(left), left, len(right), right, targets)
	}
	w := len(left)
	if len(right) > w {
		w = len(right)
	}
	out := make([]Pair, 0, len(left)*len(right))
	for wave := 0; wave < w; wave++ {
		for i, l := range left {
			if j := (i + wave) % w; j < len(right) {
				out = append(out, Pair{Server: l, Client: right[j], Wave: wave + 1})
			}
		}
	}
	return out, nil
}

func matches(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func indexOf(targets []string) map[string]int {
	m := make(map[string]int, len(targets))
	for i, n := range targets {
		m[n] = i
	}
	return m
}

func firstDuplicate(targets []string) string {
	seen := map[string]bool{}
	for _, n := range targets {
		if seen[n] {
			return n
		}
		seen[n] = true
	}
	return ""
}

// PairUnitName is the result identity of the k-th (1-based) pair of a matrix.
//
// An index, not the two node names: the name becomes a pod label value, which
// is capped at 63 characters, and two FQDN node names would blow through that
// on any real fleet. Which nodes a pair joined is recorded where it belongs —
// TestResult.Nodes — not parsed back out of a name.
//
// A RailByRail pair is "<test>-<rail>-pair-<k>", k counted within the rail.
func PairUnitName(test, rail string, k int) string {
	if rail != "" {
		return fmt.Sprintf("%s-%s-pair-%d", test, rail, k)
	}
	return fmt.Sprintf("%s-pair-%d", test, k)
}

// ExpandPairSchedule turns one Pair test carrying a PairSchedule into one
// ordinary Pair test per scheduled pair, in wave order. A test without a
// schedule is returned unchanged, so a profile written before schedules existed
// plans identically.
//
// Like ExpandVariants, this is the property to protect: every stage downstream
// (duplicate-name check, pod naming, result identity, the pair verdict, the
// cordon, delivery) sees N ordinary Pair units and needs to know nothing about
// matrices except which two nodes a unit joins and which wave it is in.
func ExpandPairSchedule(t Test, targets []string, labels map[string]map[string]string) ([]Test, error) {
	s := t.Spec.PairSchedule
	if s == nil {
		return []Test{t}, nil
	}
	if t.Spec.Scope != api.ScopePair {
		return nil, fmt.Errorf("test %q sets pairSchedule but is %s scope — a pair schedule expands a Pair test over N "+
			"nodes and has no meaning at any other scope; set scope: Pair, or remove pairSchedule",
			t.Name, t.Spec.Scope)
	}
	if _, clash := t.Axes[RailAxis]; clash && s.Pattern == api.PairRailByRail {
		return nil, fmt.Errorf("test %q already carries a variant axis %q, and a RailByRail schedule sets that axis "+
			"per pair — one of the two would silently overwrite the other", t.Name, RailAxis)
	}
	pairs, err := SchedulePairs(*s, targets, labels)
	if err != nil {
		return nil, fmt.Errorf("test %q: %w", t.Name, err)
	}
	out := make([]Test, 0, len(pairs))
	k := map[string]int{}
	for _, pr := range pairs {
		k[pr.Rail]++
		axes := CopyAxes(t.Axes)
		if pr.Rail != "" {
			if axes == nil {
				axes = map[string]string{}
			}
			axes[RailAxis] = pr.Rail
		}
		out = append(out, Test{
			Name:      PairUnitName(t.Name, pr.Rail, k[pr.Rail]),
			Required:  t.Required,
			Spec:      *t.Spec.DeepCopy(),
			Axes:      axes,
			Parent:    t.Parent,
			PairNodes: []string{pr.Server, pr.Client},
			Matrix:    t.Name,
			Wave:      pr.Wave,
			Rail:      pr.Rail,
		})
	}
	return out, nil
}

// PairOutcome is one settled pair, as the fold reads it. Only RunPassed and
// RunFailed are evidence; any other phase is a link that was not measured.
type PairOutcome struct {
	Server, Client string
	Phase          api.RunPhase
	// Value is the pair's matrix metric as reported, or "" if it did not.
	Value string
}

// FoldPairMatrix says which ENDPOINT a matrix's failing links point at.
//
// A pair's verdict is about the LINK and stays that way: this never changes a
// pair's phase or the run's. What a matrix adds is that a node's links can be
// compared with each other, so the fold names a node a SUSPECT when
//
//   - it failed with two or more DISTINCT partners — it is the common factor of
//     independent failing links; or
//   - it failed with its only measured partner (it has no passing link at all),
//     and that partner passed with somebody else — the partner is exonerated,
//     so the remaining endpoint is the better explanation.
//
// A node that failed with exactly one partner and passed with others is NOT
// condemned: one bad link is a cable, a port, a transceiver or the peer as
// often as it is this node. A failing pair neither of whose endpoints is a
// suspect is reported as a suspect LINK. Errored and skipped pairs count for
// neither side, because nothing about the link was measured.
//
// Output is sorted by node name, and each partner list is sorted, so the same
// results always fold to the same status.
func FoldPairMatrix(outcomes []PairOutcome) (nodes []api.PairMatrixNode, suspectNodes, suspectLinks []string) {
	failed := map[string]map[string]bool{}
	passed := map[string]map[string]bool{}
	seen := map[string]bool{}
	add := func(m map[string]map[string]bool, a, b string) {
		if m[a] == nil {
			m[a] = map[string]bool{}
		}
		m[a][b] = true
	}
	for _, o := range outcomes {
		seen[o.Server], seen[o.Client] = true, true
		switch o.Phase {
		case api.RunFailed:
			add(failed, o.Server, o.Client)
			add(failed, o.Client, o.Server)
		case api.RunPassed:
			add(passed, o.Server, o.Client)
			add(passed, o.Client, o.Server)
		}
	}

	suspect := map[string]bool{}
	for n := range seen {
		switch f := failed[n]; {
		case len(f) >= 2:
			suspect[n] = true
		case len(f) == 1 && len(passed[n]) == 0:
			for q := range f {
				if len(passed[q]) > 0 {
					suspect[n] = true
				}
			}
		}
	}

	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		nodes = append(nodes, api.PairMatrixNode{
			Node:       n,
			FailedWith: sortedKeys(failed[n]),
			PassedWith: sortedKeys(passed[n]),
			Suspect:    suspect[n],
		})
		if suspect[n] {
			suspectNodes = append(suspectNodes, n)
		}
	}
	for _, o := range outcomes {
		if o.Phase == api.RunFailed && !suspect[o.Server] && !suspect[o.Client] {
			suspectLinks = append(suspectLinks, o.Server+"<->"+o.Client)
		}
	}
	sort.Strings(suspectLinks)
	return nodes, suspectNodes, suspectLinks
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MatrixMetric is the measurement a matrix compares its links on: the test's
// first threshold with an ORDERING comparison, and whether higher is better.
// An Equal/NotEqual gate says nothing about which link is worse, and a matrix
// that guessed a direction would name the BEST link as the worst on every
// latency test, so ok is false and no worst link is reported.
func MatrixMetric(spec api.BurnInTestSpec) (metric string, higherIsBetter, ok bool) {
	for _, th := range spec.Thresholds {
		switch th.Comparison {
		case api.GTE:
			return th.Metric, true, true
		case api.LTE:
			return th.Metric, false, true
		}
	}
	return "", false, false
}

// WorstLink finds the measured link furthest in the wrong direction, the best
// one, and the spread between them as a percentage of the best. Values that do
// not parse as numbers are skipped — never read as zero, which would make an
// unmeasured link the worst one. ok is false when fewer than one link parsed.
func WorstLink(links []api.PairMatrixLink, higherIsBetter bool) (worst api.PairMatrixLink, worstV, bestV, spreadPct float64, ok bool) {
	first := true
	for _, l := range links {
		v, err := strconv.ParseFloat(l.Value, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		worse := func(a, b float64) bool {
			if higherIsBetter {
				return a < b
			}
			return a > b
		}
		if first {
			worst, worstV, bestV, first = l, v, v, false
			continue
		}
		if worse(v, worstV) {
			worst, worstV = l, v
		}
		if worse(bestV, v) {
			bestV = v
		}
	}
	if first {
		return api.PairMatrixLink{}, 0, 0, 0, false
	}
	if bestV != 0 {
		spreadPct = math.Abs(bestV-worstV) / math.Abs(bestV) * 100
	}
	return worst, worstV, bestV, spreadPct, true
}

// MatrixDocument is the artifact a settled matrix writes: every node, and every
// pair's phase and value in both directions of an N-by-N table, so a reader can
// see a bad row (a node) or a bad cell (a link) at a glance.
type MatrixDocument struct {
	Test    string   `json:"test"`
	Rail    string   `json:"rail,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
	Metric  string   `json:"metric,omitempty"`
	Nodes   []string `json:"nodes"`
	// Values[i][j] is the metric of the pair joining Nodes[i] and Nodes[j], or
	// null where the schedule did not pair them or the pair reported nothing.
	Values [][]*string `json:"values"`
	// Phases[i][j] is that pair's phase, "" where unpaired.
	Phases       [][]string           `json:"phases"`
	SuspectNodes []string             `json:"suspectNodes,omitempty"`
	SuspectLinks []string             `json:"suspectLinks,omitempty"`
	Links        []api.PairMatrixLink `json:"links"`
	Summary      map[string]string    `json:"summary,omitempty"`
}

// MatrixArtifact renders a summary as the MatrixDocument JSON, newline
// terminated (the artifact channel is line-oriented).
func MatrixArtifact(s api.PairMatrixSummary) (string, error) {
	seen := map[string]bool{}
	var nodes []string
	for _, l := range s.Links {
		for _, n := range []string{l.Server, l.Client} {
			if !seen[n] {
				seen[n] = true
				nodes = append(nodes, n)
			}
		}
	}
	sort.Strings(nodes)
	idx := indexOf(nodes)
	doc := MatrixDocument{
		Test: s.Test, Rail: s.Rail, Pattern: string(s.Pattern), Metric: s.Metric, Nodes: nodes,
		Values: make([][]*string, len(nodes)), Phases: make([][]string, len(nodes)),
		SuspectNodes: s.SuspectNodes, SuspectLinks: s.SuspectLinks, Links: s.Links,
	}
	for i := range nodes {
		doc.Values[i] = make([]*string, len(nodes))
		doc.Phases[i] = make([]string, len(nodes))
	}
	for _, l := range s.Links {
		a, b := idx[l.Server], idx[l.Client]
		doc.Phases[a][b], doc.Phases[b][a] = string(l.Phase), string(l.Phase)
		if l.Value != "" {
			v := l.Value
			doc.Values[a][b], doc.Values[b][a] = &v, &v
		}
	}
	if s.WorstLink != "" {
		doc.Summary = map[string]string{
			"worstLink": s.WorstLink, "worstValue": s.WorstValue,
			"bestValue": s.BestValue, "spreadPercent": s.SpreadPercent,
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

// MatrixArtifactName is the artifact name a matrix (or one rail of it) is
// stored under; a valid ConfigMap key fragment by construction.
func MatrixArtifactName(rail string) string {
	if rail != "" {
		return "pair-matrix-" + rail + ".json"
	}
	return "pair-matrix.json"
}

// FormatValue renders a float the way the matrix summary stores it.
func FormatValue(v float64) string { return strconv.FormatFloat(v, 'g', 6, 64) }
