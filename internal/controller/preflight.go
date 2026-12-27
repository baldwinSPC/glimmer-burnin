package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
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

// A target with no Node is NOT refused by default: it is not cordoned
// (cordon.go), its test fails to schedule and is recorded as an Error once the
// pod's scheduling window runs out. A run that wants it refused at once asks for
// NodeExists in spec.preflight; an operator started with
// --refuse-missing-targets (RefuseMissingTargets) runs NodeExists on every run
// whose spec.preflight does not skip it by name. Issue #1282.

// preflightOccupancy is the name the drain policy's occupancy check reports
// under. It is not a PreflightCheck: it runs whenever drain mode is Refuse,
// whether or not spec.preflight is set.
const preflightOccupancy = burninv1alpha1.PreflightOccupancyCheck

// preflightOutcome is what a pre-flight found, per check.
type preflightOutcome struct {
	// ran lists the checks that ran, in a fixed order.
	ran []string
	// failures maps a check to one line per failure, each naming its node.
	failures map[string][]string
	// notes maps a check to what it could not look at, for its condition's
	// message when it passed.
	notes map[string][]string
	// absent lists the targets with no Node, in target order. Only NodeExists
	// reads them; every other check skips them, so they are not among the
	// targets it passed on.
	absent []string
}

// readBy is how many of targets a check read: all of them for NodeExists,
// every target with a Node for any other check.
func (o *preflightOutcome) readBy(check string, targets int) int {
	if check == string(burninv1alpha1.PreflightNodeExists) {
		return targets
	}
	return targets - len(o.absent)
}

// failed reports whether any check failed.
func (o *preflightOutcome) failed() bool {
	for _, f := range o.failures {
		if len(f) > 0 {
			return true
		}
	}
	return false
}

// failedChecks lists the checks that failed, in run order.
func (o *preflightOutcome) failedChecks() []string {
	var out []string
	for _, c := range o.ran {
		if len(o.failures[c]) > 0 {
			out = append(out, c)
		}
	}
	return out
}

// lines is every failure of every check as "node: check: detail", sorted.
func (o *preflightOutcome) lines() []string {
	var out []string
	for _, c := range o.ran {
		out = append(out, o.failures[c]...)
	}
	sort.Strings(out)
	return out
}

// preflight runs every enabled check against every target.
func (r *BurnInRunReconciler) preflight(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) (*preflightOutcome, error) {
	spec := run.Spec.Preflight
	refuseOccupied := run.Spec.Target.Drain.EffectiveMode() == burninv1alpha1.DrainRefuse
	out := &preflightOutcome{failures: map[string][]string{}, notes: map[string][]string{}}
	enabled := func(c burninv1alpha1.PreflightCheck) bool {
		if spec.Enabled(c) {
			return true
		}
		return c == burninv1alpha1.PreflightNodeExists && r.RefuseMissingTargets && !spec.Skips(c)
	}
	for _, c := range burninv1alpha1.AllPreflightChecks {
		if enabled(c) {
			out.ran = append(out.ran, string(c))
		}
	}
	if refuseOccupied {
		out.ran = append(out.ran, preflightOccupancy)
	}
	if len(out.ran) == 0 {
		return out, nil
	}

	fail := func(node string, check burninv1alpha1.PreflightCheck, format string, args ...any) {
		out.failures[string(check)] = append(out.failures[string(check)],
			fmt.Sprintf("%s: %s: %s", node, check, fmt.Sprintf(format, args...)))
	}
	note := func(check burninv1alpha1.PreflightCheck, line string) {
		out.notes[string(check)] = append(out.notes[string(check)], line)
	}
	needFingerprint := spec.Enabled(burninv1alpha1.PreflightDeviceCount) || spec.Enabled(burninv1alpha1.PreflightImagesResolve)

	for _, name := range p.Targets {
		// UNCACHED, by the APIReader rule: "this node is fine" decides that the
		// run takes it.
		var node corev1.Node
		if getErr := r.uncached().Get(ctx, types.NamespacedName{Name: name}, &node); getErr != nil {
			if !apierrors.IsNotFound(getErr) {
				return nil, fmt.Errorf("pre-flight: read node %s: %w", name, getErr)
			}
			if enabled(burninv1alpha1.PreflightNodeExists) {
				fail(name, burninv1alpha1.PreflightNodeExists, "no Node of that name exists")
			}
			// Nothing else can be checked on a node that is not there. Every
			// other check that ran says so, rather than reading as passed on
			// it (#1282).
			out.absent = append(out.absent, name)
			for _, c := range out.ran {
				if c != string(burninv1alpha1.PreflightNodeExists) {
					note(burninv1alpha1.PreflightCheck(c), name+" (no Node of that name)")
				}
			}
			continue
		}

		if spec.Enabled(burninv1alpha1.PreflightNodeReady) && !nodeReady(&node) {
			fail(name, burninv1alpha1.PreflightNodeReady, "the node's Ready condition is not True")
		}
		if spec.Enabled(burninv1alpha1.PreflightHostnameLabel) {
			if got := node.Labels[corev1.LabelHostname]; got != name {
				fail(name, burninv1alpha1.PreflightHostnameLabel,
					"label %s is %q, not the node's name, so no runner pod could select it", corev1.LabelHostname, got)
			}
		}
		if spec.Enabled(burninv1alpha1.PreflightNotHeld) {
			if hold, ok := node.Annotations[burninv1alpha1.AnnotationFailureHoldKey()]; ok {
				rec, _ := parseFailureHold(hold)
				fail(name, burninv1alpha1.PreflightNotHeld,
					"held out of service by failed run %s (%s); clear it with `burnin release %s` once the node is fixed",
					rec.Run, rec.Action, name)
			}
		}
		if spec.Enabled(burninv1alpha1.PreflightDevicesAllocatable) {
			for _, short := range unallocatableDevices(p.Tests, &node, isFabricResourceOf) {
				fail(name, burninv1alpha1.PreflightDevicesAllocatable, "%s", short)
			}
		}
		if spec.Enabled(burninv1alpha1.PreflightFabricPrerequisites) {
			for _, short := range unallocatableDevices(p.Tests, &node, func(t *plannedTest, res corev1.ResourceName) bool {
				return !isFabricResourceOf(t, res)
			}) {
				fail(name, burninv1alpha1.PreflightFabricPrerequisites, "%s", short)
			}
		}

		var fp *burninv1alpha1.NodeFingerprint
		if needFingerprint {
			var err error
			if fp, err = r.preflightFingerprint(ctx, name); err != nil {
				return nil, fmt.Errorf("pre-flight: %w", err)
			}
		}
		if spec.Enabled(burninv1alpha1.PreflightDeviceCount) {
			switch {
			case fp == nil:
				note(burninv1alpha1.PreflightDeviceCount, name+" (no NodeFingerprint)")
			case len(fp.Status.GPUs) == 0:
				note(burninv1alpha1.PreflightDeviceCount, name+" (its NodeFingerprint records no accelerator)")
			default:
				if have := len(gpusFromAllocatable(node.Status.Allocatable)); have != len(fp.Status.GPUs) {
					fail(name, burninv1alpha1.PreflightDeviceCount,
						"its NodeFingerprint records %d accelerator(s) and the node can allocate %d",
						len(fp.Status.GPUs), have)
				}
			}
		}
		if spec.Enabled(burninv1alpha1.PreflightImagesResolve) {
			for _, short := range unresolvableImages(p.Tests, vendorsOf(fp)) {
				fail(name, burninv1alpha1.PreflightImagesResolve, "%s", short)
			}
		}

		if refuseOccupied {
			pods, listErr := r.occupants(ctx, name, run.Spec.Target.Drain)
			if listErr != nil {
				return nil, fmt.Errorf("pre-flight: %w", listErr)
			}
			if len(pods) > 0 {
				out.failures[preflightOccupancy] = append(out.failures[preflightOccupancy],
					fmt.Sprintf("%s: %s: drain mode Refuse and %d pod(s) the drain policy selects are on it (%s)",
						name, preflightOccupancy, len(pods), podRefs(pods)))
			}
		}
	}
	for _, f := range out.failures {
		sort.Strings(f)
	}
	return out, nil
}

// preflightFingerprint reads a target's NodeFingerprint, UNCACHED for the same
// reason the node is. nil, and no error, when this operator was told no
// fingerprint namespace or the node has no fingerprint yet: absence is reported
// by the check that needed it, not treated as a failure of the read.
func (r *BurnInRunReconciler) preflightFingerprint(ctx context.Context, node string) (*burninv1alpha1.NodeFingerprint, error) {
	if r.FingerprintNamespace == "" {
		return nil, nil
	}
	var fp burninv1alpha1.NodeFingerprint
	key := types.NamespacedName{Namespace: r.FingerprintNamespace, Name: fingerprintName(node)}
	if err := r.uncached().Get(ctx, key, &fp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read fingerprint of %s: %w", node, err)
	}
	return &fp, nil
}

// applyPreflightConditions records each check that ran as its own condition:
// True when it passed on every target it read, False naming every failing
// node, and Unknown when it found no fault but read no target at all. targets
// is the number of targets; a target with no Node is read by NodeExists alone.
func (r *BurnInRunReconciler) applyPreflightConditions(run *burninv1alpha1.BurnInRun, o *preflightOutcome, targets int) {
	for _, check := range o.ran {
		c := metav1.Condition{
			Type:               burninv1alpha1.PreflightConditionType(check),
			ObservedGeneration: run.Generation,
			LastTransitionTime: metav1.NewTime(r.now()),
		}
		read := o.readBy(check, targets)
		switch f := o.failures[check]; {
		case len(f) > 0:
			c.Status = metav1.ConditionFalse
			c.Reason = burninv1alpha1.ReasonPreflightCheckFailed
			c.Message = strings.Join(f, "; ")
		case read == 0:
			// Not True: a check that looked at nothing has not passed. Not
			// False either: it found no fault, and False is what refuses a
			// run. Unknown, as a comparison with nothing to compare is
			// elsewhere (expected_hardware.go).
			c.Status = metav1.ConditionUnknown
			c.Reason = burninv1alpha1.ReasonPreflightNoTargetRead
			c.Message = "read no target"
			if n := o.notes[check]; len(n) > 0 {
				c.Message += ": not compared on " + strings.Join(n, ", ")
			}
		default:
			c.Status = metav1.ConditionTrue
			c.Reason = burninv1alpha1.ReasonPreflightCheckPassed
			c.Message = fmt.Sprintf("passed on %d target(s)", read)
			if n := o.notes[check]; len(n) > 0 {
				c.Message += "; not compared on " + strings.Join(n, ", ")
			}
		}
		c.Message = clampConditionMessage(c.Message)
		apimeta.SetStatusCondition(&run.Status.Conditions, c)
	}
}

// isFabricResourceOf reports whether a resource a test requests is a FABRIC
// prerequisite: a non-accelerator extended resource of a Pair- or Group-scope
// test. Those are FabricPrerequisites' to check; every other extended resource
// is DevicesAllocatable's.
func isFabricResourceOf(t *plannedTest, name corev1.ResourceName) bool {
	if t.Spec.Scope != burninv1alpha1.ScopePair && t.Spec.Scope != burninv1alpha1.ScopeGroup {
		return false
	}
	return !isAcceleratorResource(name)
}

// unresolvableImages names every planned test whose runner image does not
// resolve for a node of this vendor. vendor "" is unknown, not a mismatch:
// Resolve answers the default for it, exactly as the pod builder will.
func unresolvableImages(tests []plannedTest, vendors []string) []string {
	var out []string
	seen := map[string]bool{}
	for i := range tests {
		t := &tests[i]
		if _, err := runnerimages.ResolveTest(&t.Spec, vendors); err != nil {
			line := fmt.Sprintf("test %s: %v", t.Name, err)
			if !seen[line] {
				seen[line] = true
				out = append(out, line)
			}
		}
	}
	sort.Strings(out)
	return out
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
//
// skip leaves out the resources another check owns.
func unallocatableDevices(tests []plannedTest, node *corev1.Node, skip func(*plannedTest, corev1.ResourceName) bool) []string {
	var out []string
	seen := map[string]bool{}
	for i := range tests {
		t := &tests[i]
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
			if !isDeviceResource(name) || (skip != nil && skip(t, name)) {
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

// preflightRefusal is the synthetic admission result's message for a failed
// pre-flight: every failure, so a sink that never reads conditions still learns
// which node failed which check.
func preflightRefusal(o *preflightOutcome) string {
	return fmt.Sprintf("refused by pre-flight, before any node was cordoned: %s. No hardware was tested here. "+
		"Fix the target(s) and re-create this run", strings.Join(o.lines(), "; "))
}

// preflightAdmittedMessage is the Admitted condition's message for a failed
// pre-flight. It names the failing checks and leaves the per-node detail to
// their own conditions.
func preflightAdmittedMessage(o *preflightOutcome) string {
	failed := o.failedChecks()
	types := make([]string, len(failed))
	for i, c := range failed {
		types[i] = burninv1alpha1.PreflightConditionType(c)
	}
	return fmt.Sprintf("refused by pre-flight, before any node was cordoned: %s failed; see the %s condition(s)",
		strings.Join(failed, ", "), strings.Join(types, ", "))
}
