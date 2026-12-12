package controller

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// Rack-synchronised power steps: power-swing at Group scope.
//
// # What it is
//
// A Group-scope power-swing test runs on every target node, and the ranks meet
// at a start barrier (rack_barrier.h, carried byte-identically by
// runners/power-swing and runners/power-swing-rocm) so every node's devices
// step idle -> full at the same instant: the millisecond step train in pulse
// mode, or the seconds-scale duty cycle in soak mode, whose later ramps stay
// on the grid the barrier agreed. That is the transient a
// power shelf or busbar sees, and no single node can produce it. The operator
// side needs nothing new to run it: Group scope already gives each rank its
// rank, the group size and the root's DNS name, which is all the barrier needs.
//
// # Why it is refused without a power budget
//
// Every other test this operator runs loads nodes independently, and the
// facility sees their average. This one exists to put the SUM of every target's
// step on one feed at once, on purpose. So it does not start until two things
// are written down:
//
//   - the budget: the BurnInRun annotation burnin.glimmer.ai/rack-power-budget-watts,
//     a positive whole number of watts the facility has agreed this step may draw;
//   - each target's draw: the Node annotation burnin.glimmer.ai/power-watts, the
//     same annotation the facility ceiling and the per-rack limits read.
//
// The sum of the targets' draws must fit the budget. Every gap fails closed:
// no budget, a target with no draw or one that does not parse, or a sum over
// the budget refuses the run at start, before any cordon or pod. Staging the
// amplitude is then a matter of the target list: start with two nodes, and add
// nodes run by run while the budget allows.
//
// The node read is UNCACHED. Its answer decides whether hardware is driven past
// what it was budgeted for, which is the rule APIReader's comment states.
//
// Both modes meet at the barrier on both images (the ROCm image's pulse mode
// shares pulse_core.h with the CUDA one). A mode neither image knows is
// refused here, because a rank that ran something else would report a rack
// step that never happened. The rack alignment against the power shelf is
// read at the end of the run, in rackalign.go.
const (
	rackPulseModeEnv = "BURNIN_POWER_SWING_MODE"
)

func rackPulseBudgetAnnotation() string { return identity.Key("rack-power-budget-watts") }

func rackPulseNodeWattsAnnotation() string { return identity.Key("power-watts") }

// isRackPulse reports whether a planned test is a rack-synchronised power step.
func isRackPulse(t plannedTest) bool {
	return t.Spec.Kind == burninv1alpha1.KindPowerSwing && t.Spec.Scope == burninv1alpha1.ScopeGroup
}

// pulseModeOf is the mode the runner will see. The last setting wins, as it
// does in the pod's env.
func pulseModeOf(spec *burninv1alpha1.BurnInTestSpec) string {
	mode := ""
	if spec.Runner == nil {
		return mode
	}
	for _, e := range spec.Runner.Env {
		if e.Name == rackPulseModeEnv {
			mode = e.Value
		}
	}
	return mode
}

// parseWatts reads a whole, non-negative number of watts. Anything else is
// unreadable, never zero: a draw that is guessed as nothing is the failure this
// guard exists to prevent.
func parseWatts(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

// refuseUnbudgetedRackPulse is the guard. It returns a refusal (a plain error,
// which start records as the run's Error) or, separately, a transient read
// error to retry.
func (r *BurnInRunReconciler) refuseUnbudgetedRackPulse(
	ctx context.Context, run *burninv1alpha1.BurnInRun, tests []plannedTest, targets []string,
) (refusal error, transient error) {
	var rack []plannedTest
	for _, t := range tests {
		if isRackPulse(t) {
			rack = append(rack, t)
		}
	}
	if len(rack) == 0 {
		return nil, nil
	}

	for _, t := range rack {
		switch mode := pulseModeOf(&t.Spec); mode {
		case "", "soak", "pulse":
		default:
			return fmt.Errorf(
				"test %q is power-swing at Group scope, which steps every target node at one instant, but its runner "+
					"mode is %q, which no power-swing image meets the group's start barrier in — set runner.env "+
					"%s to soak or pulse",
				t.Name, displayMode(mode), rackPulseModeEnv), nil
		}
	}

	raw, ok := run.Annotations[rackPulseBudgetAnnotation()]
	if !ok {
		return fmt.Errorf(
			"test %q steps all %d target nodes' power at one instant, and this run declares no power budget for that — "+
				"set the BurnInRun annotation %s to the watts the facility has agreed this step may draw; the sum of "+
				"the targets' %s annotations must fit it",
			rack[0].Name, len(targets), rackPulseBudgetAnnotation(), rackPulseNodeWattsAnnotation()), nil
	}
	budget, ok := parseWatts(raw)
	if !ok || budget == 0 {
		return fmt.Errorf("the BurnInRun annotation %s=%q is not a positive whole number of watts",
			rackPulseBudgetAnnotation(), raw), nil
	}

	var total int64
	var unknown []string
	for _, name := range targets {
		var node corev1.Node
		if err := r.uncached().Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			if apierrors.IsNotFound(err) {
				unknown = append(unknown, name+" (no such node)")
				continue
			}
			return nil, err
		}
		v, has := node.Annotations[rackPulseNodeWattsAnnotation()]
		w, ok := parseWatts(v)
		switch {
		case !has:
			unknown = append(unknown, name+" (no annotation)")
		case !ok:
			unknown = append(unknown, fmt.Sprintf("%s (%q)", name, v))
		default:
			total += w
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf(
			"test %q steps every target at one instant, so each target's draw must be known: %d node(s) have no "+
				"readable %s annotation (whole watts): %s",
			rack[0].Name, len(unknown), rackPulseNodeWattsAnnotation(), strings.Join(unknown, ", ")), nil
	}
	if total > budget {
		return fmt.Errorf(
			"test %q would step %d nodes drawing %d W together, over this run's power budget of %d W (%s) — "+
				"target fewer nodes, or raise the budget once the facility agrees",
			rack[0].Name, len(targets), total, budget, rackPulseBudgetAnnotation()), nil
	}
	return nil, nil
}

func displayMode(m string) string {
	if m == "" {
		return "soak (the default)"
	}
	return m
}
