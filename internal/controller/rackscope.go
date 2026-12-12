package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Rack scope: one verdict per rack, over its trays.
//
// A rack is accepted or rejected as a unit, but what runs on it is per tray: a
// compute tray is a node, and a burn-in on it is a Node-scope execution in
// every respect — its own pod, its own result, its own place under the run's
// cap and the rack limits. So a Rack-scope test EXECUTES exactly like a
// Node-scope one (executionUnits, advance and the deadline and cancel settles
// all take the default path), and this file only adds the rack's verdict on
// top: status.rackVerdicts, one per (test, rack), naming the trays that
// disagree.
//
// The rack verdict never decides the run. A tray that failed has already
// failed the run through its own result, and a rack verdict that could pass
// what a tray failed would be a second, weaker judge. It exists so "17 of 18
// trays passed" cannot be read as a rack that passed.

// maxDissentNamed bounds how many dissenting trays a verdict's message names.
const maxDissentNamed = 16

// rackVerdictSkeleton places every target of every Rack-scope test in its
// rack, and refuses a run in which that cannot be done: a tray with no rack
// label would be left out of every rack's verdict, and the rack it is really in
// would pass without it. Nil when the plan has no Rack-scope test.
//
// Membership is read once, at start, and pinned; a relabelled node does not
// move between verdicts mid-run.
func (r *BurnInRunReconciler) rackVerdictSkeleton(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	p *plan,
) ([]burninv1alpha1.RackVerdict, []burninv1alpha1.TopologyVerdict, error) {
	var tests []string
	for _, t := range p.Tests {
		if t.Spec.Scope == burninv1alpha1.ScopeRack {
			tests = append(tests, t.Name)
		}
	}
	if len(tests) == 0 {
		return nil, nil, nil
	}
	key := r.rackKey(run)
	rackOf := map[string]string{}
	trays := map[string][]burninv1alpha1.RackTray{}
	topo := topologyGroups{}
	for _, name := range p.Targets {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			return nil, nil, fmt.Errorf("read target node %s to place it in a rack for a Rack-scope test: %w", name, err)
		}
		rack := node.Labels[key]
		if rack == "" {
			return nil, nil, fmt.Errorf(
				"a Rack-scope test needs every target in a rack, but node %s has no %s label; label it, "+
					"or set spec.racks.topologyKey to the label that names its rack", name, key)
		}
		if _, seen := rackOf[name]; seen {
			continue
		}
		rackOf[name] = rack
		tray := burninv1alpha1.RackTray{Node: name, Tray: node.Labels[burninv1alpha1.LabelTrayKey()]}
		trays[rack] = append(trays[rack], tray)
		topo.place(&node, tray)
	}
	racks := make([]string, 0, len(trays))
	for rack := range trays {
		racks = append(racks, rack)
	}
	sort.Strings(racks)

	out := make([]burninv1alpha1.RackVerdict, 0, len(tests)*len(racks))
	for _, test := range tests {
		for _, rack := range racks {
			out = append(out, burninv1alpha1.RackVerdict{
				Test:  test,
				Rack:  rack,
				Phase: burninv1alpha1.RunPending,
				Trays: append([]burninv1alpha1.RackTray(nil), trays[rack]...),
			})
		}
	}
	return out, topo.verdicts(tests), nil
}

// recountRacks rederives every rack verdict from its trays' results. final
// says the run is settling, so a tray still owed a result never ran and leaves
// its rack unjudged rather than Running forever.
func recountRacks(run *burninv1alpha1.BurnInRun, final bool) {
	for i := range run.Status.RackVerdicts {
		v := &run.Status.RackVerdicts[i]
		for j := range v.Trays {
			tray := &v.Trays[j]
			tray.Phase = ""
			if res := resultFor(run, v.Test, tray.Node); res != nil {
				tray.Phase = res.Phase
			}
		}
		v.Phase, v.Message = rackVerdict(v.Trays, final)
	}
	for i := range run.Status.TopologyVerdicts {
		v := &run.Status.TopologyVerdicts[i]
		for j := range v.Trays {
			tray := &v.Trays[j]
			tray.Phase = ""
			if res := resultFor(run, v.Test, tray.Node); res != nil {
				tray.Phase = res.Phase
			}
		}
		v.Phase, v.Message = rackVerdict(v.Trays, final)
	}
}

// rackVerdict combines trays' phases into the rack's, fail-closed: Passed only
// when every tray passed; Failed as soon as any tray failed; otherwise a rack
// with a tray that errored, skipped or never ran is unjudged (Error), and one
// whose only shortfall is cancellation is Cancelled.
func rackVerdict(trays []burninv1alpha1.RackTray, final bool) (burninv1alpha1.RunPhase, string) {
	var passed, failed, errored, skipped, cancelled, owed, started int
	var dissent []string
	for _, t := range trays {
		switch t.Phase {
		case burninv1alpha1.RunPassed:
			passed++
			continue
		case burninv1alpha1.RunFailed:
			failed++
		case burninv1alpha1.RunError:
			errored++
		case burninv1alpha1.RunSkipped:
			skipped++
		case burninv1alpha1.RunCancelled:
			cancelled++
		default:
			owed++
			if t.Phase != "" && t.Phase != burninv1alpha1.RunPending {
				started++
			}
			if !final {
				continue
			}
		}
		phase := string(t.Phase)
		if !t.Phase.IsTerminal() {
			phase = "never ran"
		}
		dissent = append(dissent, fmt.Sprintf("%s %s", trayName(t), phase))
	}

	var phase burninv1alpha1.RunPhase
	switch {
	case failed > 0:
		phase = burninv1alpha1.RunFailed
	case owed > 0 && !final:
		phase = burninv1alpha1.RunPending
		if started > 0 || passed+errored+skipped+cancelled > 0 {
			phase = burninv1alpha1.RunRunning
		}
	case errored > 0 || skipped > 0 || owed > 0:
		phase = burninv1alpha1.RunError
	case cancelled > 0:
		phase = burninv1alpha1.RunCancelled
	default:
		phase = burninv1alpha1.RunPassed
	}

	msg := fmt.Sprintf("%d of %d tray(s) passed", passed, len(trays))
	if owed > 0 && !final {
		msg += fmt.Sprintf(", %d still owed a result", owed)
	}
	if len(dissent) > 0 {
		named := dissent
		if len(named) > maxDissentNamed {
			named = named[:maxDissentNamed]
		}
		msg += "; dissent: " + strings.Join(named, ", ")
		if extra := len(dissent) - len(named); extra > 0 {
			msg += fmt.Sprintf(" and %d more", extra)
		}
	}
	return phase, msg
}

// trayName is how a tray is spelled in a verdict message.
func trayName(t burninv1alpha1.RackTray) string {
	if t.Tray != "" {
		return fmt.Sprintf("tray %s (%s)", t.Tray, t.Node)
	}
	return t.Node
}
