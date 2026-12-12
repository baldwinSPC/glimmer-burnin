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
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Admission, part two: the operator's own policy.
//
// admission.go answers "is anybody else already driving these nodes?". This
// file answers the two questions a shared fleet adds: "may THIS namespace drive
// them at all, and with how much?" and "does the room have the headroom for
// one more run?". Both are answered from the cluster-scoped BurnInPolicy, which
// the run's author cannot write, and both are answered at the same moment as
// the conflict check — before the plan is pinned, so a refusal holds nothing.
//
// No policy means no restriction: a cluster that never created one keeps the
// behaviour it had before policies existed. Everything past that is fail
// closed — an unlisted namespace, a node that cannot be read, a selector that
// does not parse, a node whose power draw is unknown under a power budget all
// refuse, because a check that could not be made is not a check that passed.

// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninpolicies,verbs=get

// loadPolicy reads the BurnInPolicy, or nil when there is none.
//
// UNCACHED, for the reason the run list in findConflict is: a policy tightened
// a second ago must govern the next admission, and an informer that has not
// caught up would admit under the old one. It also keeps the grant to a bare
// get on one object rather than a cluster-wide watch.
//
// A CRD that is not installed is the same as no policy — no policy can exist
// without it — and not an error that wedges every run on an older install.
func (r *BurnInRunReconciler) loadPolicy(ctx context.Context) (*burninv1alpha1.BurnInPolicy, error) {
	var p burninv1alpha1.BurnInPolicy
	err := r.uncached().Get(ctx, types.NamespacedName{Name: burninv1alpha1.BurnInPolicyName}, &p)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read BurnInPolicy %q for admission: %w", burninv1alpha1.BurnInPolicyName, err)
	}
	return &p, nil
}

// namespacePolicyFor is the entry governing ns, or nil when ns is not listed.
func namespacePolicyFor(p *burninv1alpha1.BurnInPolicy, ns string) *burninv1alpha1.NamespacePolicy {
	for i := range p.Spec.Namespaces {
		if p.Spec.Namespaces[i].Namespace == ns {
			return &p.Spec.Namespaces[i]
		}
	}
	return nil
}

// specMaxConcurrentNodes is what the run's author asked for, before any
// admitted ceiling: the number a namespace ceiling is compared against.
func specMaxConcurrentNodes(run *burninv1alpha1.BurnInRun) int32 {
	if run.Spec.MaxConcurrentNodes == nil || *run.Spec.MaxConcurrentNodes < 1 {
		return 1
	}
	return *run.Spec.MaxConcurrentNodes
}

// checkNamespacePolicy decides whether the run's namespace may do what the run
// asks. It returns a refusal message, or "" and the ceilings to hold the run
// to. An error means the check could not be made and the run is retried.
func (r *BurnInRunReconciler) checkNamespacePolicy(
	ctx context.Context,
	p *burninv1alpha1.BurnInPolicy,
	run *burninv1alpha1.BurnInRun,
	targets []string,
) (string, *burninv1alpha1.AdmittedCeilings, error) {
	ns := run.Namespace
	sortedTargets := append([]string(nil), targets...)
	sort.Strings(sortedTargets)

	entry := namespacePolicyFor(p, ns)
	if entry == nil {
		return fmt.Sprintf("refused: BurnInPolicy %q does not list namespace %q, so it may not target node(s) %s. "+
			"No node was cordoned. Ask the cluster administrator to add the namespace to the policy",
			p.Name, ns, strings.Join(sortedTargets, ", ")), nil, nil
	}

	selector, err := metav1.LabelSelectorAsSelector(&entry.NodeSelector)
	if err != nil {
		return fmt.Sprintf("refused: BurnInPolicy %q has a node selector for namespace %q that does not parse (%v), "+
			"so no node can be shown to be permitted. No node was cordoned", p.Name, ns, err), nil, nil
	}
	var denied []string
	for _, name := range sortedTargets {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			if apierrors.IsNotFound(err) {
				// A node that does not exist cannot be shown to match, and a
				// node created later under this name could be any node.
				denied = append(denied, name+" (no such node)")
				continue
			}
			return "", nil, fmt.Errorf("read node %s for policy admission: %w", name, err)
		}
		if !selector.Matches(labels.Set(node.Labels)) {
			denied = append(denied, name)
		}
	}
	if len(denied) > 0 {
		return fmt.Sprintf("refused: BurnInPolicy %q does not permit namespace %q to target node(s) %s. "+
			"No node was cordoned and no hardware was tested",
			p.Name, ns, strings.Join(denied, ", ")), nil, nil
	}

	if forced(run) && !entry.AllowForce {
		return fmt.Sprintf("refused: namespace %q may not set spec.force under BurnInPolicy %q — force overrides "+
			"another run's claim on a node, which is the cluster administrator's call. No node was cordoned",
			ns, p.Name), nil, nil
	}

	asked := specMaxConcurrentNodes(run)
	if entry.MaxConcurrentNodes != nil && asked > *entry.MaxConcurrentNodes {
		return fmt.Sprintf("refused: spec.maxConcurrentNodes is %d, over the ceiling of %d BurnInPolicy %q sets for "+
			"namespace %q. Lower it and re-create the run; it is refused rather than lowered for you because the "+
			"number of nodes loaded at once is part of what a verdict measured",
			asked, *entry.MaxConcurrentNodes, p.Name, ns), nil, nil
	}

	// Under a policy the run is ALWAYS held to the concurrency it was admitted
	// with, ceiling or not: the facility count below is made against it, and a
	// count a later spec edit could exceed is no count.
	ceilings := &burninv1alpha1.AdmittedCeilings{MaxConcurrentNodes: &asked}
	if entry.MaxRunSeconds != nil {
		if d := run.Spec.DeadlineSeconds; d != nil && *d > *entry.MaxRunSeconds {
			return fmt.Sprintf("refused: spec.deadlineSeconds is %d, over the %ds BurnInPolicy %q allows a run in "+
				"namespace %q to hold its targets", *d, *entry.MaxRunSeconds, p.Name, ns), nil, nil
		}
		ceiling := *entry.MaxRunSeconds
		ceilings.DeadlineSeconds = &ceiling
	}
	return "", ceilings, nil
}

// facilityLoad is what one run can drive at once.
type facilityLoad struct {
	nodes int
	watts int64
}

// runLoad is the most a run can drive at once: its admitted concurrency over
// its targets, and the draw of the hungriest that many of them, each counted at
// share percent of its full-load draw (powershare.go). unknown lists nodes
// whose draw no rule gives, when a power budget needs it.
func (r *BurnInRunReconciler) runLoad(
	ctx context.Context,
	f *burninv1alpha1.FacilityPolicy,
	run *burninv1alpha1.BurnInRun,
	targets []string,
	share int,
) (facilityLoad, []string, error) {
	k := maxConcurrentNodes(run)
	if len(targets) < k {
		k = len(targets)
	}
	load := facilityLoad{nodes: k}
	if f.MaxPowerWatts == nil || k == 0 {
		return load, nil, nil
	}

	var watts []int64
	var unknown []string
	for _, name := range targets {
		w, ok, err := r.nodeWatts(ctx, f, name)
		if err != nil {
			return load, nil, err
		}
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		watts = append(watts, scaledWatts(w, share))
	}
	sort.Slice(watts, func(i, j int) bool { return watts[i] > watts[j] })
	for i := 0; i < k && i < len(watts); i++ {
		load.watts += watts[i]
	}
	sort.Strings(unknown)
	return load, unknown, nil
}

// nodeWatts is a node's full-load draw under the policy: the first matching
// NodePower rule, else NodePowerWatts. ok is false when neither applies.
func (r *BurnInRunReconciler) nodeWatts(ctx context.Context, f *burninv1alpha1.FacilityPolicy, name string) (int64, bool, error) {
	var node corev1.Node
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
		if !apierrors.IsNotFound(err) {
			return 0, false, fmt.Errorf("read node %s for facility admission: %w", name, err)
		}
		// A node that is gone draws nothing a rule can match; it still
		// gets the default if there is one.
	}
	set := labels.Set(node.Labels)
	for _, rule := range f.NodePower {
		sel, err := metav1.LabelSelectorAsSelector(&rule.NodeSelector)
		if err != nil {
			continue
		}
		if sel.Matches(set) {
			return rule.Watts, true, nil
		}
	}
	if f.NodePowerWatts != nil {
		return *f.NodePowerWatts, true, nil
	}
	return 0, false, nil
}

// facilityVerdict is what checkFacility decided about one run.
type facilityVerdict struct {
	// refuse is a refusal message: the run can never be counted, or can never
	// fit, so waiting would only hold up every run behind it. Empty otherwise.
	refuse string
	// breach says why the run does not fit NOW, with no verdict on what to do
	// about it: under spec.admission Queue the run waits, otherwise it is
	// refused. Empty when the run fits.
	breach string
	// ahead is how many runs ahead of this one in admission order were counted.
	ahead int
}

// checkFacility decides whether one more run fits under the facility ceilings,
// counting every run ahead of it in admission order — the same order, and the
// same uncached list, as the conflict check, so two runs racing for the last
// slot cannot both take it.
//
// Runs that are themselves still waiting count too, and that is what makes a
// queue for facility headroom first-come first-served rather than a race: a
// run created later counts every older waiter's load as though it were already
// admitted, so it cannot take the headroom an older waiter is waiting for, and
// a wide run is never starved by a stream of narrow ones.
//
// The message never names another run: the runs counted may belong to other
// namespaces, and their names are not this namespace's business.
func (r *BurnInRunReconciler) checkFacility(
	ctx context.Context,
	p *burninv1alpha1.BurnInPolicy,
	run *burninv1alpha1.BurnInRun,
	targets []string,
	share int,
) (facilityVerdict, error) {
	var v facilityVerdict
	f := p.Spec.Facility
	if f == nil || (f.MaxCordonedNodes == nil && f.MaxPowerWatts == nil) {
		return v, nil
	}

	mine, unknown, err := r.runLoad(ctx, f, run, targets, share)
	if err != nil {
		return v, err
	}
	if len(unknown) > 0 {
		v.refuse = fmt.Sprintf("refused: BurnInPolicy %q sets a facility power budget but gives no draw for node(s) %s, "+
			"so this run cannot be counted against it. No node was cordoned",
			p.Name, strings.Join(unknown, ", "))
		return v, nil
	}
	// A run over a ceiling on its own would wait forever, and every run
	// behind it with it.
	if c := f.MaxCordonedNodes; c != nil && mine.nodes > int(*c) {
		v.refuse = fmt.Sprintf("refused: this run can drive %d node(s) at once, over the facility ceiling of %d in "+
			"BurnInPolicy %q on its own, so it could never be admitted. No node was cordoned. Lower "+
			"spec.maxConcurrentNodes and re-create the run", mine.nodes, *c, p.Name)
		return v, nil
	}
	if c := f.MaxPowerWatts; c != nil && mine.watts > *c {
		v.refuse = fmt.Sprintf("refused: this run can draw %dW at once, over the facility budget of %dW in "+
			"BurnInPolicy %q on its own, so it could never be admitted. No node was cordoned. Lower "+
			"spec.maxConcurrentNodes and re-create the run", mine.watts, *c, p.Name)
		return v, nil
	}

	var runs burninv1alpha1.BurnInRunList
	if err := r.uncached().List(ctx, &runs); err != nil {
		return v, fmt.Errorf("list runs for facility admission: %w", err)
	}
	var others facilityLoad
	for i := range runs.Items {
		other := &runs.Items[i]
		if other.UID == run.UID || !runHolds(other) || !admissionOrder(other, run) {
			continue
		}
		// A run ahead counts at its pinned plan's share; one still waiting,
		// with no plan yet, at the whole draw.
		load, unknownOther, err := r.runLoad(ctx, f, other, r.targetsOf(ctx, other), runPowerPercent(ctx, other))
		if err != nil {
			return v, err
		}
		if len(unknownOther) > 0 {
			// Fail closed: a run ahead on a node of unknown draw means the
			// room's load is unknown, and a budget over an unknown is no
			// budget. It blocks admission until that run is gone.
			v.breach = fmt.Sprintf("BurnInPolicy %q sets a facility power budget but gives no draw for "+
				"node(s) %s, which a run ahead of this one is using, so the room's load cannot be counted",
				p.Name, strings.Join(unknownOther, ", "))
			v.ahead++
			continue
		}
		if load.nodes > 0 {
			v.ahead++
		}
		others.nodes += load.nodes
		others.watts += load.watts
	}
	if v.breach != "" {
		return v, nil
	}

	if c := f.MaxCordonedNodes; c != nil && others.nodes+mine.nodes > int(*c) {
		v.breach = fmt.Sprintf("admitting this run would have %d node(s) under burn-in at once across all runs "+
			"(%d already admitted or ahead in the queue, %d for this run), over the facility ceiling of %d in "+
			"BurnInPolicy %q", others.nodes+mine.nodes, others.nodes, mine.nodes, *c, p.Name)
		return v, nil
	}
	if c := f.MaxPowerWatts; c != nil && others.watts+mine.watts > *c {
		v.breach = fmt.Sprintf("admitting this run would put %dW of burn-in load on the facility at once "+
			"(%dW already admitted or ahead in the queue, %dW for this run), over the budget of %dW in "+
			"BurnInPolicy %q", others.watts+mine.watts, others.watts, mine.watts, *c, p.Name)
		return v, nil
	}
	v.ahead = 0
	return v, nil
}
