// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"fmt"
	"sort"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Pair is one link a PairSchedule measures: Server and Client are target
// names, and Wave is the 1-based wave it runs in.
type Pair struct {
	Server string
	Client string
	Wave   int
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
	}
	return nil, fmt.Errorf("pair schedule pattern %q is not one this version knows (AllPairs, Ring, Bipartite)", s.Pattern)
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
func PairUnitName(test string, k int) string { return fmt.Sprintf("%s-pair-%d", test, k) }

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
	pairs, err := SchedulePairs(*s, targets, labels)
	if err != nil {
		return nil, fmt.Errorf("test %q: %w", t.Name, err)
	}
	out := make([]Test, 0, len(pairs))
	for k, pr := range pairs {
		out = append(out, Test{
			Name:      PairUnitName(t.Name, k+1),
			Required:  t.Required,
			Spec:      *t.Spec.DeepCopy(),
			Axes:      CopyAxes(t.Axes),
			Parent:    t.Parent,
			PairNodes: []string{pr.Server, pr.Client},
			Matrix:    t.Name,
			Wave:      pr.Wave,
		})
	}
	return out, nil
}

// PairOutcome is one settled pair, as the fold reads it. Only RunPassed and
// RunFailed are evidence; any other phase is a link that was not measured.
type PairOutcome struct {
	Server, Client string
	Phase          api.RunPhase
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
