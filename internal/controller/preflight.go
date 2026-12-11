package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Pre-flight: spec.preflight. Issue #632.
//
// Nothing used to look at a target before the run took it. A typo'd node name
// was cordoned (or rather, not — it does not exist), its pod sat unschedulable
// for the scheduling grace period, and the run ended as Error several minutes
// later having said nothing useful. A node that was NotReady, or labelled so
// that the runner's hostname selector could never match it, failed the same
// slow way.
//
// The checks run in start(), after admission and after the plan is built and
// BEFORE it is pinned: the run still holds nothing — no finalizer, no cordon,
// no pod — so a refusal costs nothing to undo, which is the same reason
// admission sits there.

// preflightOccupancy is the label the drain policy's occupancy check reports
// under. It is not a PreflightCheck: it runs whenever drain mode is Refuse,
// whether or not spec.preflight is set.
const preflightOccupancy = "NodeOccupied"

// preflight runs every enabled check against every target and returns one line
// per failure, sorted, or nil when every check passed. ran lists the checks
// that were run, for the admission message.
func (r *BurnInRunReconciler) preflight(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) (failures, ran []string, err error) {
	spec := run.Spec.Preflight
	refuseOccupied := run.Spec.Target.Drain.EffectiveMode() == burninv1alpha1.DrainRefuse
	for _, c := range burninv1alpha1.AllPreflightChecks {
		if spec.Enabled(c) {
			ran = append(ran, string(c))
		}
	}
	if refuseOccupied {
		ran = append(ran, preflightOccupancy)
	}
	if len(ran) == 0 {
		return nil, nil, nil
	}

	fail := func(node string, check string, format string, args ...any) {
		failures = append(failures, fmt.Sprintf("%s: %s: %s", node, check, fmt.Sprintf(format, args...)))
	}

	for _, name := range p.Targets {
		// UNCACHED, by the APIReader rule: "this node is fine" decides that the
		// run takes it.
		var node corev1.Node
		if getErr := r.uncached().Get(ctx, types.NamespacedName{Name: name}, &node); getErr != nil {
			if !apierrors.IsNotFound(getErr) {
				return nil, nil, fmt.Errorf("pre-flight: read node %s: %w", name, getErr)
			}
			if spec.Enabled(burninv1alpha1.PreflightNodeExists) {
				fail(name, string(burninv1alpha1.PreflightNodeExists), "no Node of that name exists")
			}
			// Nothing else can be checked on a node that is not there.
			continue
		}

		if spec.Enabled(burninv1alpha1.PreflightNodeReady) && !nodeReady(&node) {
			fail(name, string(burninv1alpha1.PreflightNodeReady), "the node's Ready condition is not True")
		}
		if spec.Enabled(burninv1alpha1.PreflightHostnameLabel) {
			if got := node.Labels[corev1.LabelHostname]; got != name {
				fail(name, string(burninv1alpha1.PreflightHostnameLabel),
					"label %s is %q, not the node's name, so no runner pod could select it", corev1.LabelHostname, got)
			}
		}
		if spec.Enabled(burninv1alpha1.PreflightNotHeld) {
			if hold, ok := node.Annotations[burninv1alpha1.AnnotationFailureHold]; ok {
				rec, _ := parseFailureHold(hold)
				fail(name, string(burninv1alpha1.PreflightNotHeld),
					"held out of service by failed run %s (%s); clear it with `burnin release %s` once the node is fixed",
					rec.Run, rec.Action, name)
			}
		}
		if spec.Enabled(burninv1alpha1.PreflightDevicesAllocatable) {
			for _, short := range unallocatableDevices(p.Tests, &node) {
				fail(name, string(burninv1alpha1.PreflightDevicesAllocatable), "%s", short)
			}
		}
		if refuseOccupied {
			pods, listErr := r.occupants(ctx, name, run.Spec.Target.Drain)
			if listErr != nil {
				return nil, nil, fmt.Errorf("pre-flight: %w", listErr)
			}
			if len(pods) > 0 {
				fail(name, preflightOccupancy, "drain mode Refuse and %d pod(s) the drain policy selects are on it (%s)",
					len(pods), podRefs(pods))
			}
		}
	}
	sort.Strings(failures)
	return failures, ran, nil
}

// nodeReady reports whether a node's NodeReady condition is True.
func nodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// unallocatableDevices names every device a planned test requests in a larger
// quantity than the node can allocate. Only extended resources are compared:
// cpu and memory are the scheduler's ordinary business and fluctuate with
// whatever else is on the node, while a device count is a property of the
// hardware.
func unallocatableDevices(tests []plannedTest, node *corev1.Node) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range tests {
		want := corev1.ResourceList{}
		for name, q := range t.Spec.Resources.Requests {
			want[name] = q
		}
		for name, q := range t.Spec.Resources.Limits {
			if cur, ok := want[name]; !ok || q.Cmp(cur) > 0 {
				want[name] = q
			}
		}
		for name, q := range want {
			if !isDeviceResource(name) {
				continue
			}
			have := node.Status.Allocatable[name]
			if q.Cmp(have) <= 0 {
				continue
			}
			line := fmt.Sprintf("test %s requests %s %s and the node can allocate %s", t.Name, q.String(), name, have.String())
			if !seen[line] {
				seen[line] = true
				out = append(out, line)
			}
		}
	}
	sort.Strings(out)
	return out
}

// preflightRefusal is the admission message for a failed pre-flight.
func preflightRefusal(failures []string) string {
	return fmt.Sprintf("refused by pre-flight, before any node was cordoned: %s. No hardware was tested here. "+
		"Fix the target(s) and re-create this run", strings.Join(failures, "; "))
}
