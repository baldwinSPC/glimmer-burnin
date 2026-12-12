// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

// Concurrent groups: a combined-load soak (#940).
//
// A profile's spec.concurrentGroups names tests it already plans and runs them
// AT THE SAME TIME on each target node. pkg/plan.ApplyConcurrentGroups refuses
// a member that cannot hold load for the shared window, pins the window onto
// every member, and makes the members contiguous in the plan. Everything else
// follows from four small hooks, so the single-test path reads as it did:
//
//   - THE SWEEP (execute) carries on through a group's members instead of
//     stopping at the first one in flight, and stops on leaving the group while
//     any member still owes a result. Every member launches through advance,
//     the one place load is added, so the cap, the rack gate, the facility
//     ceiling and the cordon see the group as ONE unit on its node: the first
//     member takes the slot and the node, and the rest find the node already
//     held and loaded and add nothing (wave.admits, ceilingAdmits).
//   - LOAD SHAPING (gateLaunch) draws one start jitter for the whole group,
//     keyed on the group, so its members' first pods are due together; the
//     run's ramp is the group's shared warm-up for every member that ramps.
//   - RETRIES (retryLimitFor) are off for a member: a retry would run it alone.
//   - ADMISSION (checkConcurrentFit) refuses, before any node is touched, a
//     group whose members' summed requests a target cannot hold — two members
//     each asking for the whole board would otherwise leave the second pod
//     Pending beside the first, a "combined" load that is one runner.
//
// The combined node verdict (status.concurrentVerdicts) is derived from the
// members' own results and is fail-closed: Passed only when every member
// passed on that node.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// concurrentGroups is the plan's groups, each with its members in plan order,
// in the order the groups first appear.
func (p *plan) concurrentGroups() (names []string, members map[string][]plannedTest) {
	members = map[string][]plannedTest{}
	for _, t := range p.Tests {
		if t.Concurrent == "" {
			continue
		}
		if _, ok := members[t.Concurrent]; !ok {
			names = append(names, t.Concurrent)
		}
		members[t.Concurrent] = append(members[t.Concurrent], t)
	}
	return names, members
}

// concurrentMembers is the set of test names in one group.
func (p *plan) concurrentMembers(group string) map[string]bool {
	out := map[string]bool{}
	for _, t := range p.Tests {
		if t.Concurrent == group {
			out[t.Name] = true
		}
	}
	return out
}

// concurrentVerdictSkeleton is one verdict per (group, target), with every
// member listed and no phase yet. Pinned with the plan's status write; the
// phases are filled in by recountConcurrent.
func concurrentVerdictSkeleton(p *plan) []burninv1alpha1.ConcurrentVerdict {
	names, members := p.concurrentGroups()
	var out []burninv1alpha1.ConcurrentVerdict
	for _, g := range names {
		for _, node := range p.Targets {
			v := burninv1alpha1.ConcurrentVerdict{Group: g, Node: node, Phase: burninv1alpha1.RunPending}
			for _, m := range members[g] {
				v.Members = append(v.Members, burninv1alpha1.ConcurrentMember{Test: m.Name})
			}
			out = append(out, v)
		}
	}
	return out
}

// recountConcurrent rederives every combined verdict from its members'
// results. final says the run is settling, so a member still owed a result
// never ran and leaves the combined load unjudged rather than Running forever.
func recountConcurrent(run *burninv1alpha1.BurnInRun, final bool) {
	for i := range run.Status.ConcurrentVerdicts {
		v := &run.Status.ConcurrentVerdicts[i]
		for j := range v.Members {
			m := &v.Members[j]
			m.Phase = ""
			if res := resultFor(run, m.Test, v.Node); res != nil {
				m.Phase = res.Phase
			}
		}
		v.Phase, v.Message = concurrentVerdict(v.Members, final)
	}
}

// concurrentVerdict folds members' phases into the node's combined verdict.
// Pure, so every case is a table row. The precedence is the rack roll-up's:
// a measured failure under the combined load is a fact about the node that
// nothing else erases; anything short of every member passing is not a pass.
func concurrentVerdict(members []burninv1alpha1.ConcurrentMember, final bool) (burninv1alpha1.RunPhase, string) {
	var passed, failed, unjudged, cancelled, owed, started int
	var dissent []string
	for _, m := range members {
		switch m.Phase {
		case burninv1alpha1.RunPassed:
			passed++
			continue
		case burninv1alpha1.RunFailed:
			failed++
		case burninv1alpha1.RunError, burninv1alpha1.RunSkipped:
			unjudged++
		case burninv1alpha1.RunCancelled:
			cancelled++
		default:
			owed++
			if m.Phase != "" && m.Phase != burninv1alpha1.RunPending {
				started++
			}
			if !final {
				continue
			}
		}
		phase := string(m.Phase)
		if !m.Phase.IsTerminal() {
			phase = "never ran"
		}
		dissent = append(dissent, fmt.Sprintf("%s %s", m.Test, phase))
	}

	var phase burninv1alpha1.RunPhase
	switch {
	case failed > 0:
		phase = burninv1alpha1.RunFailed
	case owed > 0 && !final:
		phase = burninv1alpha1.RunPending
		if started > 0 || passed+unjudged+cancelled > 0 {
			phase = burninv1alpha1.RunRunning
		}
	case unjudged > 0 || owed > 0:
		phase = burninv1alpha1.RunError
	case cancelled > 0:
		phase = burninv1alpha1.RunCancelled
	default:
		phase = burninv1alpha1.RunPassed
	}

	msg := fmt.Sprintf("%d of %d member(s) passed under combined load", passed, len(members))
	if owed > 0 && !final {
		msg += fmt.Sprintf(", %d still owed a result", owed)
	}
	if len(dissent) > 0 {
		msg += "; dissent: " + strings.Join(dissent, ", ")
	}
	return phase, msg
}

// checkConcurrentFit refuses a group whose members cannot all be placed on a
// target at once: for every resource any member requests, the members' summed
// requests must fit the node's allocatable. A device is never double-booked
// this way — the kubelet hands each pod its own devices, and a sum past the
// board is a pod that would sit Pending beside its partners for the whole
// window. A target that cannot be read is refused, never assumed to fit.
//
// It needs a cluster read, so it runs at start beside the other admission
// checks, before the plan is pinned and while the run holds nothing.
func (r *BurnInRunReconciler) checkConcurrentFit(ctx context.Context, p *plan) error {
	names, members := p.concurrentGroups()
	if len(names) == 0 {
		return nil
	}
	nodes := map[string]*corev1.Node{}
	for _, name := range p.Targets {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			return fmt.Errorf("read target node %s to fit its concurrent groups: %w", name, err)
		}
		nodes[name] = &node
	}
	var bad []string
	for _, g := range names {
		need := summedRequests(members[g])
		for _, name := range p.Targets {
			if why := fitsAllocatable(need, nodes[name].Status.Allocatable); why != "" {
				bad = append(bad, fmt.Sprintf("concurrent group %q does not fit node %s: %s", g, name, why))
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("InfeasibleConcurrentGroup: %s — its members would not all run at once, so no combined load could be measured; no verdict",
		strings.Join(bad, "; "))
}

// summedRequests is what the members ask of one node together: each
// container's request, or its limit where it set no request (the apiserver
// defaults the one from the other, and an extended resource must have both
// equal), summed per resource.
func summedRequests(members []plannedTest) corev1.ResourceList {
	out := corev1.ResourceList{}
	for _, m := range members {
		res := kindDefaultResources(m.Spec.Kind, m.Spec.Resources)
		seen := map[corev1.ResourceName]bool{}
		for name, q := range res.Requests {
			seen[name] = true
			addQuantity(out, name, q)
		}
		for name, q := range res.Limits {
			if !seen[name] {
				addQuantity(out, name, q)
			}
		}
	}
	return out
}

func addQuantity(list corev1.ResourceList, name corev1.ResourceName, q resource.Quantity) {
	sum := list[name]
	sum.Add(q)
	list[name] = sum
}

// fitsAllocatable says which resources need exceeds, or "".
func fitsAllocatable(need, allocatable corev1.ResourceList) string {
	names := make([]string, 0, len(need))
	for name := range need {
		names = append(names, string(name))
	}
	sort.Strings(names)
	var over []string
	for _, n := range names {
		q := need[corev1.ResourceName(n)]
		if q.IsZero() {
			continue
		}
		have, ok := allocatable[corev1.ResourceName(n)]
		if !ok {
			over = append(over, fmt.Sprintf("%s %s requested, the node advertises none", n, q.String()))
			continue
		}
		if q.Cmp(have) > 0 {
			over = append(over, fmt.Sprintf("%s %s requested together, %s allocatable", n, q.String(), have.String()))
		}
	}
	return strings.Join(over, ", ")
}
