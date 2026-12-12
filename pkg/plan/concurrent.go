package plan

import (
	"fmt"
	"strings"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// ApplyConcurrentGroups resolves a profile's spec.concurrentGroups against its
// planned executions (#940): it checks that every member names exactly one
// execution that can share a node's load window, pins the group's shared
// duration onto each member, marks each with its group, and moves every
// group's members together in plan order — to the position of the group's
// first member — so the sweep reaches them as one contiguous run of tests.
//
// It is pure and is called on the operator's side only; the bare-metal
// dispatcher refuses a profile with groups (RefuseConcurrentGroups) rather
// than running them one after another and reporting a combined load that
// never happened.
//
// With no groups it returns tests unchanged, so a profile written before
// groups existed plans identically.
func ApplyConcurrentGroups(tests []Test, groups []api.ConcurrentGroup) ([]Test, error) {
	if len(groups) == 0 {
		return tests, nil
	}
	byName := map[string][]int{}
	for i := range tests {
		byName[tests[i].Name] = append(byName[tests[i].Name], i)
		if parent := tests[i].Parent; parent != "" && parent != tests[i].Name {
			byName[parent] = append(byName[parent], i)
		}
	}
	out := make([]Test, len(tests))
	copy(out, tests)
	groupOf := map[int]string{}
	var bad []string
	seenGroup := map[string]bool{}
	for _, g := range groups {
		if seenGroup[g.Name] {
			bad = append(bad, fmt.Sprintf("concurrent group %q is declared twice", g.Name))
			continue
		}
		seenGroup[g.Name] = true
		if len(g.Tests) < 2 {
			bad = append(bad, fmt.Sprintf("concurrent group %q names %d test(s); a combined load needs at least two", g.Name, len(g.Tests)))
			continue
		}
		if g.DurationSeconds < 1 {
			bad = append(bad, fmt.Sprintf("concurrent group %q has no durationSeconds; its members share one window and it must be set", g.Name))
			continue
		}
		for _, member := range g.Tests {
			idx := byName[member]
			if len(idx) != 1 {
				bad = append(bad, fmt.Sprintf("concurrent group %q: test %q matches %d planned executions, want exactly one (a variant parent expands to several; name one cell)", g.Name, member, len(idx)))
				continue
			}
			i := idx[0]
			if prior, ok := groupOf[i]; ok {
				bad = append(bad, fmt.Sprintf("test %q is in concurrent groups %q and %q; a test can hold load in one group only", member, prior, g.Name))
				continue
			}
			if why := unsharable(out[i].Spec, out[i].Required); why != "" {
				bad = append(bad, fmt.Sprintf("concurrent group %q: test %q %s", g.Name, member, why))
				continue
			}
			groupOf[i] = g.Name
			out[i].Concurrent = g.Name
			out[i].Spec.DurationSeconds = g.DurationSeconds
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%d concurrent-group problem(s), so the run is refused before any node is touched: %s",
			len(bad), strings.Join(bad, "; "))
	}

	// Contiguous: each group's members, in their own plan order, at the place
	// of the group's first member. Everything else keeps its order.
	ordered := make([]Test, 0, len(out))
	placed := map[string]bool{}
	for i := range out {
		g := out[i].Concurrent
		if g == "" {
			ordered = append(ordered, out[i])
			continue
		}
		if placed[g] {
			continue
		}
		placed[g] = true
		for j := i; j < len(out); j++ {
			if out[j].Concurrent == g {
				ordered = append(ordered, out[j])
			}
		}
	}
	return ordered, nil
}

// unsharable says why a test cannot be a member of a concurrent group, or "".
// Every refusal is a case where the member would not hold its load for the
// group's whole window on one node, so the combined verdict would describe a
// load that never happened.
func unsharable(spec api.BurnInTestSpec, required bool) string {
	switch {
	case !required:
		return "is optional; every member's verdict is part of the combined node verdict, so every member must be required"
	case spec.Scope != "" && spec.Scope != api.ScopeNode:
		return fmt.Sprintf("is %s scope; a concurrent group holds load on one node, so only Node-scope tests can join it", spec.Scope)
	case spec.Kind.BurstOnly():
		return fmt.Sprintf("is %s, which is burst-only: it finishes in moments whatever window it is given, so it cannot hold load for the group's duration", spec.Kind)
	case spec.Redfish != nil:
		return "is out-of-band; it runs off the node and puts no load on it"
	case spec.Soak != nil:
		return "is a segmented soak; its window is many pods long and its segment boundaries would not line up with the other members'"
	case spec.RepeatCount != nil && *spec.RepeatCount > 1:
		return "repeats; every repeat after the first would run outside the group's shared window"
	}
	return ""
}

// RefuseConcurrentGroups is the bare-metal dispatcher's answer to a profile
// with spec.concurrentGroups: it runs tests one at a time, so a combined-load
// soak cannot be honoured there, and running the members in sequence would
// report a combined load that never happened.
func RefuseConcurrentGroups(groups []api.ConcurrentGroup) error {
	if len(groups) == 0 {
		return nil
	}
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		names = append(names, g.Name)
	}
	return fmt.Errorf("the profile declares concurrent group(s) %s; a combined-load soak runs its members at the same time on one node, which only the operator schedules — run it in-cluster, or remove spec.concurrentGroups to run the tests one after another",
		strings.Join(names, ", "))
}
