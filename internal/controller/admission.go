package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Admission: the cross-run interlock.
//
// MaxConcurrentNodes bounds concurrency WITHIN a run. Until this file existed
// nothing bounded it ACROSS runs, and the two are not the same guarantee. The
// cap is a facility interlock — N nodes at full power is N nodes' worth of heat
// and current in a real room — and two runs each honouring a cap of 1 on the
// SAME node defeat it entirely while each believes it is compliant.
//
// The cordon cannot mediate this and never could. Runner pods must tolerate
// node.kubernetes.io/unschedulable, because the operator cordons the node it is
// about to test and without the toleration the run would deadlock waiting for a
// pod the scheduler will never place. That same toleration means a second run's
// pods land happily on the first run's cordoned node. The cordon keeps OTHER
// PEOPLE's workloads off a node under test; it says nothing about a second
// burn-in. So the guard has to be admission, before any pod exists.
//
// Observed on a two-node GB10 cluster (issue #81): three BurnInRuns created
// seconds apart against the same two nodes, every one of them failing
// thermal-soak with exit 137 — the kubelet killing sustained full-load soaks
// that were competing for one machine. The operator reported Error, correctly,
// and an operator reading it had no way to tell that the cause was another run.
//
// REFUSE BY DEFAULT; QUEUE ONLY WHEN ASKED. A burn-in is scheduled maintenance
// against hardware somebody is waiting on, and a run that silently waits behind
// another has an unpredictable duration and an unpredictable end time — which
// is precisely what a maintenance window cannot tolerate. A refusal is
// immediate, terminal and legible, and re-running is one `kubectl create` away.
//
// Queueing is that explicit policy field: spec.admission Queue. A queued run is
// NOT silent — it stays Pending with Admitted=False (reason Queued) naming the
// run in its way, and status.queuePosition saying how many are ahead — and it
// is bounded by spec.startingDeadlineSeconds. The queue is not a data
// structure anybody maintains: it is admissionOrder applied to the runs that
// contend for a node, which is already first-come first-served, so a queued
// run waits behind every older run on any of its nodes and ahead of every
// younger one, and a run on disjoint nodes never waits at all. That also means
// a queue survives a manager restart with nothing to recover.

// admissionOrder decides which of two runs contending for the same node wins.
//
// It exists for the dead heat, and the dead heat is the common case: a control
// plane dispatching runs, or `kubectl apply -f dir/`, creates them within the
// same second, so both are Pending and neither has cordoned anything when the
// other looks. Without a total order both would look at the other, see a run
// that has not started, admit itself, and the interlock would hold only when it
// was not needed.
//
// A run that has STARTED always wins, whatever the clock says — it already has
// pods on hardware, and there is no reading of "first" under which the run
// holding the node is not it. Otherwise the older creation timestamp wins, and
// UID breaks the tie because creation timestamps have one-second granularity
// and two runs created in the same second must still order deterministically.
// It must be a strict total order: were it ever to report that neither of two
// runs precedes the other, both would admit.
func admissionOrder(a, b *burninv1alpha1.BurnInRun) bool {
	aStarted, bStarted := a.Status.StartedAt != nil, b.Status.StartedAt != nil
	if aStarted != bStarted {
		return aStarted
	}
	if !a.CreationTimestamp.Time.Equal(b.CreationTimestamp.Time) {
		return a.CreationTimestamp.Time.Before(b.CreationTimestamp.Time)
	}
	return string(a.UID) < string(b.UID)
}

// runHolds reports whether a run is in a position to be occupying nodes.
//
// The finalizer is the authority, not the phase, and the difference is not
// academic. The cordon finalizer IS the standing record that a run still owes
// the cluster something — a node to give back, a pod to stop — and it is
// removed only after both are done. A run that is terminal, or being deleted,
// but still carrying it may still have a runner at full power on the node; a
// deletion is not instantaneous, and `kubectl delete burninrun` on a
// misbehaving run is precisely the moment somebody launches a replacement. A
// phase-only check would admit that replacement onto hardware the first run has
// not let go of yet.
//
// A run that has not started has no finalizer and is caught by the phase
// instead: it has not taken anything, but it is next in line for these nodes and
// the admission order is what decides between the two.
//
// The cost of being this conservative is that a run wedged in deletion — a
// finalizer that cannot complete because a node is unreachable — blocks new runs
// on its targets. That is the honest answer while it is genuinely still holding
// them, it is visible (the object is right there, stuck), and spec.force is the
// documented way past it.
func runHolds(run *burninv1alpha1.BurnInRun) bool {
	if controllerutil.ContainsFinalizer(run, burninv1alpha1.FinalizerCordonCleanup) {
		return true
	}
	return !isTerminal(run.Status.Phase)
}

// conflict is one other run that already holds targets this run wants.
type conflict struct {
	run   *burninv1alpha1.BurnInRun
	nodes []string
}

// describeFor names the conflicting run as the run in namespace viewer may see
// it. A run in the same namespace is named in full. A run in ANOTHER namespace
// is not: a refusal is written to the refused run's status and delivered to its
// sinks, and another tenant's run names say what that tenant is doing and
// when. The nodes are named either way — they are this run's own targets — and
// the operator log keeps the full name for whoever administers the cluster.
func (c *conflict) describeFor(viewer string) string {
	if c.run.Namespace == viewer {
		return fmt.Sprintf("BurnInRun %s/%s", c.run.Namespace, c.run.Name)
	}
	return "a BurnInRun in another namespace"
}

// findConflict looks for an already-admitted run whose targets overlap this
// one's, and returns the first such run in admission order.
//
// THE LIST IS UNCACHED, and that is the whole point rather than an optimisation.
// The reproduction is runs created seconds apart; an informer that has not yet
// observed the run created two seconds ago answers "nothing is running", both
// runs admit, and the guard has failed in exactly the scenario it was written
// for. This is the third read in this controller that goes to the apiserver, and
// it obeys the same rule as the other two: a read goes uncached when a stale
// answer costs the fleet something it cannot get back — here, two full-power
// soaks on one machine.
//
// At fleet scale that list is every run in the cluster on every admission, and
// --admission-index (on by default) replaces it with findConflictIndexed below, which keeps the
// rule — nothing is decided on a cached run — while reading only candidates.
//
// Runs are listed across ALL namespaces because Nodes are cluster-scoped. Two
// runs in different namespaces contend for the same hardware just as thoroughly
// as two in one, and a per-namespace guard would be a guard with a hole in it
// that nothing in the cluster announces.
//
// ahead counts every such run, which is the run's position in the queue for its
// nodes when it is queued.
func (r *BurnInRunReconciler) findConflict(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	targets []string,
) (found *conflict, ahead int, err error) {
	wanted := make(map[string]bool, len(targets))
	for _, n := range targets {
		wanted[n] = true
	}

	if r.AdmissionIndex {
		return r.findConflictIndexed(ctx, run, wanted)
	}

	var runs burninv1alpha1.BurnInRunList
	if err := r.uncached().List(ctx, &runs); err != nil {
		return nil, 0, fmt.Errorf("list runs for admission: %w", err)
	}

	for i := range runs.Items {
		var counted bool
		found, counted = r.considerForConflict(ctx, run, &runs.Items[i], wanted, found)
		if counted {
			ahead++
		}
	}
	return found, ahead, nil
}

// considerForConflict folds one other run into the conflict found so far, and
// reports whether that run is ahead of this one on an overlapping node (which
// counts towards the queue position).
func (r *BurnInRunReconciler) considerForConflict(
	ctx context.Context,
	run, other *burninv1alpha1.BurnInRun,
	wanted map[string]bool,
	found *conflict,
) (*conflict, bool) {
	if other.UID == run.UID {
		return found, false
	}
	if !runHolds(other) || !admissionOrder(other, run) {
		return found, false
	}
	overlap := r.overlappingTargets(ctx, other, wanted)
	if len(overlap) == 0 {
		return found, false
	}
	// Report the run that would win against every other contender, not
	// merely the first one the list happened to yield: the message names a
	// run for a human to go and look at, and naming a different one on each
	// pass would be worse than naming none.
	if found == nil || admissionOrder(other, found.run) {
		return &conflict{run: other, nodes: overlap}, true
	}
	return found, true
}

// findConflictIndexed is findConflict at fleet scale (--admission-index).
//
// The uncached list above costs every run in the cluster, with its status and
// its pinned plan, on every admission. This path asks the cache's
// indexRunHeldNode index which runs could be holding any wanted node — plus
// every run not yet pinned — and then RE-READS EACH OF THOSE FROM THE APISERVER
// before deciding anything, so no decision is taken on a cached status.
//
// What the cache can still miss is a run it has not observed at all, and that
// is the reason the uncached list was written. It is bounded here by how a
// single manager's informer works rather than by luck:
//
//   - every run created BEFORE this one is in the cache, because this reconcile
//     was itself triggered by the same informer delivering this run, and an
//     informer delivers one resource's watch events in resourceVersion order;
//   - a run created AFTER this one that has already started was reconciled by
//     this same manager (or by a predecessor, whose successor's cache syncs
//     before any reconcile), so it is in the cache too;
//   - what remains is a later run that has not started, and it loses admission
//     order to this one unless it was created in the same second with a
//     smaller UID. That window is the one the uncached list also has — between
//     this run's list and its own status write — and the later run closes it
//     the same way: when it reconciles, it finds this run in the index and
//     reads it fresh.
//
// The manager enables it by default; --admission-index=false restores the
// uncached list. See issue #636.
func (r *BurnInRunReconciler) findConflictIndexed(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	wanted map[string]bool,
) (found *conflict, ahead int, err error) {
	// unpinnedRunKey FIRST. A holding run's keys only ever move one way —
	// unpinned, then its plan's nodes, then none once it lets go — and each
	// key is a separate read, so a run can change keys between two of them.
	// Read in that same direction and a run that moves is caught by the later
	// read; read nodes first and an older run that pins in between is in
	// neither answer, and this run admits beside it (#983).
	keys := make([]string, 0, len(wanted)+1)
	for n := range wanted {
		keys = append(keys, n)
	}
	sort.Strings(keys)
	keys = append([]string{unpinnedRunKey}, keys...)

	candidates := map[types.NamespacedName]bool{}
	for _, key := range keys {
		var runs burninv1alpha1.BurnInRunList
		if err := r.List(ctx, &runs, client.MatchingFields{indexRunHeldNode: key}); err != nil {
			return nil, 0, fmt.Errorf("list runs holding %s for admission: %w", key, err)
		}
		for i := range runs.Items {
			if runs.Items[i].UID == run.UID {
				continue
			}
			candidates[client.ObjectKeyFromObject(&runs.Items[i])] = true
		}
	}

	names := make([]types.NamespacedName, 0, len(candidates))
	for k := range candidates {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool { return names[i].String() < names[j].String() })

	for _, key := range names {
		var other burninv1alpha1.BurnInRun
		if err := r.uncached().Get(ctx, key, &other); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, 0, fmt.Errorf("read run %s for admission: %w", key, err)
		}
		var counted bool
		found, counted = r.considerForConflict(ctx, run, &other, wanted, found)
		if counted {
			ahead++
		}
	}
	return found, ahead, nil
}

// overlappingTargets is which of `wanted` another run is targeting.
//
// The other run's PINNED plan is used whenever it has one, because that is the
// node list it will actually execute against and it cannot change afterwards. A
// run that has not pinned yet has its selector re-resolved; a selector that
// resolves to nothing yields no overlap, which is correct — a run that can never
// find a target cannot be holding one, and refusing a legitimate run on the
// strength of a broken one would be the guard causing the outage.
//
// That selector re-resolution reads NODES through the cache, unlike the run list
// above, and deliberately so: a run resolves its own targets from the same cache
// in start(), so using a different source here would let admission believe the
// other run is testing a node that run will never touch. Consistency between the
// two readings is what matters, and it is the same reading either way.
func (r *BurnInRunReconciler) overlappingTargets(
	ctx context.Context,
	other *burninv1alpha1.BurnInRun,
	wanted map[string]bool,
) []string {
	seen := map[string]bool{}
	var overlap []string
	for _, n := range r.targetsOf(ctx, other) {
		if wanted[n] && !seen[n] {
			seen[n] = true
			overlap = append(overlap, n)
		}
	}
	sort.Strings(overlap)
	return overlap
}

// targetsOf is the node list another run will execute against: its pinned plan
// when it has one, else its selector re-resolved (see overlappingTargets).
func (r *BurnInRunReconciler) targetsOf(ctx context.Context, other *burninv1alpha1.BurnInRun) []string {
	if p, pinned, err := loadPlan(other); err == nil && pinned {
		return p.Targets
	}
	resolved, err := r.resolveTargets(ctx, other)
	if err != nil {
		return nil
	}
	return resolved
}

// admit is the gate. It returns false when the run must not proceed, having
// already driven it to a terminal refusal.
//
// It runs ONCE, at start, before the plan is pinned and therefore before the
// run has a finalizer, a cordon or a pod. A refused run has touched nothing,
// which is what makes refusing safe to do this bluntly.
func (r *BurnInRunReconciler) admit(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	targets []string,
	sinks []string,
	share int,
) (bool, ctrl.Result, error) {
	// The operator's policy first: whether this namespace may drive these nodes
	// at all is a question that comes before whether somebody else already is.
	// See admission_policy.go.
	policy, err := r.loadPolicy(ctx)
	if err != nil {
		return false, ctrl.Result{}, err
	}
	run.Status.AdmittedCeilings = nil
	if policy != nil {
		message, ceilings, err := r.checkNamespacePolicy(ctx, policy, run, targets)
		if err != nil {
			return false, ctrl.Result{}, err
		}
		if message != "" {
			run.Status.QueuePosition = 0
			return r.refuseWith(ctx, run, sinks, burninv1alpha1.ReasonNotPermitted, message)
		}
		run.Status.AdmittedCeilings = ceilings
	}

	found, ahead, err := r.findConflict(ctx, run, targets)
	if err != nil {
		// An admission check that could not be performed is not an admission.
		// Retrying costs a reconcile; guessing costs a node.
		return false, ctrl.Result{}, err
	}
	if found != nil && !forced(run) {
		if queued(run) {
			return r.wait(ctx, run, sinks, ahead, conflictHold(run, found))
		}
		message := fmt.Sprintf(
			"refused: %s is already testing %s. Two burn-ins on one node are two full-power "+
				"loads on one machine — the facility interlock (maxConcurrentNodes) bounds only ONE run's "+
				"fan-out, so neither run can see the other's load — and the measurements contend for the "+
				"very resources they are measuring. No hardware was tested here. Re-create this run once "+
				"that run finishes, or set spec.force to accept the contention deliberately",
			found.describeFor(run.Namespace), strings.Join(found.nodes, ", "))
		return r.refuseWith(ctx, run, sinks, burninv1alpha1.ReasonTargetsBusy, message)
	}

	if policy != nil {
		v, err := r.checkFacility(ctx, policy, run, targets, share)
		if err != nil {
			return false, ctrl.Result{}, err
		}
		if v.refuse != "" {
			run.Status.QueuePosition = 0
			return r.refuseWith(ctx, run, sinks, burninv1alpha1.ReasonFacilityCeiling, v.refuse)
		}
		if v.breach != "" {
			// Over the room's headroom NOW. A queued run waits for it in
			// admission order; any other run is refused, as it always was.
			if queued(run) {
				return r.wait(ctx, run, sinks, v.ahead, facilityHold(policy, v.breach))
			}
			run.Status.QueuePosition = 0
			return r.refuseWith(ctx, run, sinks, burninv1alpha1.ReasonFacilityCeiling,
				"refused: "+v.breach+". No node was cordoned. Re-create the run when load has come down, "+
					"or set spec.admission: Queue to wait for headroom")
		}
	}

	run.Status.QueuePosition = 0
	if found == nil {
		r.setAdmitted(run, metav1.ConditionTrue, burninv1alpha1.ReasonRunAdmitted,
			"no other active run holds these targets")
		return r.admitAcceleratorModes(ctx, run, targets, sinks)
	}

	// Say it loudly and record it. A verdict measured while another run was
	// driving the same node is not comparable to one measured alone, and six
	// months later the only thing that will still say so is this condition.
	// The log names the other run in full; the condition, which the run's own
	// namespace reads, does not when that run is in another namespace.
	log.FromContext(ctx).Info("spec.force admitted a run onto nodes another run is already testing",
		"conflictingRun", found.run.Namespace+"/"+found.run.Name, "nodes", found.nodes)
	r.setAdmitted(run, metav1.ConditionTrue, burninv1alpha1.ReasonRunForced,
		fmt.Sprintf("spec.force admitted this run while %s is holding %s — results measured under "+
			"contention are not comparable to results measured alone",
			found.describeFor(run.Namespace), strings.Join(found.nodes, ", ")))
	// spec.force accepts contention, not an undeclared accelerator mode.
	return r.admitAcceleratorModes(ctx, run, targets, sinks)
}

// refuseWith records a refused admission and drives the run to Error.
func (r *BurnInRunReconciler) refuseWith(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	reason, message string,
) (bool, ctrl.Result, error) {
	r.setAdmitted(run, metav1.ConditionFalse, reason, message)
	res, err := r.refuse(ctx, run, sinks, message)
	return false, res, err
}

// refuse drives a run to a terminal, non-verdict Error with the reason recorded
// as a result.
//
// It mirrors finalizeError rather than reusing it because the two say different
// things: finalizeError means the run's own spec could not be resolved, this
// means the run is fine and the fleet is busy. The result is synthetic — no
// Kind, which is the marker (TestResult.IsSynthetic), no Scope, no Nodes.
func (r *BurnInRunReconciler) refuse(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	message string,
) (ctrl.Result, error) {
	log.FromContext(ctx).Info("refusing to admit run", "run", run.Name, "reason", message)
	now := metav1.NewTime(r.now())
	run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
		Name:       burninv1alpha1.SyntheticResultAdmission,
		Phase:      burninv1alpha1.RunError,
		FinishedAt: &now,
		Message:    message,
	})
	return r.terminate(ctx, run, sinks, burninv1alpha1.RunError)
}

// setAdmitted records the admission decision on the run.
func (r *BurnInRunReconciler) setAdmitted(run *burninv1alpha1.BurnInRun, status metav1.ConditionStatus, reason, message string) {
	r.admissionEvent(run, status, reason, message)
	apimeta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               burninv1alpha1.ConditionRunAdmitted,
		Status:             status,
		Reason:             reason,
		Message:            clampConditionMessage(message),
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
	})
}

// queuePollInterval is how often a queued run asks again. The run it waits on
// finishing raises no event on THIS run, so the backstop poll is the only
// thing that moves the queue; it is short because the wait it adds is idle
// hardware that is already free.
const queuePollInterval = 15 * time.Second

// queueHold is what a queued run is waiting for, in the words each message
// about it needs.
type queueHold struct {
	// behind names what the run waits behind, for the cancel message.
	behind string
	// detail is behind with what it holds, for the starting-deadline refusal.
	detail string
	// waiting is the Admitted message while the run waits; it is formatted
	// with the run's position.
	waiting func(position int) string
	// logMsg and logKV are the operator log line when the wait changes.
	logMsg string
	logKV  []any
}

// conflictHold is a run waiting behind another run holding its targets.
func conflictHold(run *burninv1alpha1.BurnInRun, found *conflict) queueHold {
	who := found.describeFor(run.Namespace)
	return queueHold{
		behind: who,
		detail: fmt.Sprintf("%s (holding %s)", who, strings.Join(found.nodes, ", ")),
		waiting: func(ahead int) string {
			return fmt.Sprintf("queued: position %d — %d active run(s) ahead on these targets, the first of them %s. "+
				"Admitted first-come first-served as they finish", ahead, ahead, who)
		},
		logMsg: "run queued behind another run holding its targets",
		logKV:  []any{"blockingRun", found.run.Namespace + "/" + found.run.Name, "nodes", found.nodes},
	}
}

// facilityHold is a run waiting for headroom under the BurnInPolicy facility
// ceilings. breach says which ceiling, in numbers, and never names a run.
func facilityHold(p *burninv1alpha1.BurnInPolicy, breach string) queueHold {
	who := fmt.Sprintf("the facility ceiling in BurnInPolicy %q", p.Name)
	return queueHold{
		behind: who,
		detail: fmt.Sprintf("%s (%s)", who, breach),
		waiting: func(ahead int) string {
			return fmt.Sprintf("queued: position %d — waiting for facility headroom: %s. Runs waiting for "+
				"headroom are admitted first-come first-served as load comes down", ahead, breach)
		},
		logMsg: "run queued for facility headroom",
		logKV:  []any{"policy", p.Name, "breach", breach},
	}
}

// wait keeps a queued run Pending, saying what it is waiting behind, or
// refuses it once it has waited past its starting deadline.
//
// It writes status only when what it says has changed, so a run queued for a
// day behind a long soak is not a status write every fifteen seconds.
func (r *BurnInRunReconciler) wait(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	ahead int,
	hold queueHold,
) (bool, ctrl.Result, error) {
	// A queued run holds nothing, so cancelling it is immediate and has
	// nothing to clean up — and it must be possible, or the only way out of a
	// queue would be deleting the evidence that the run was ever asked for.
	if cancelRequested(run) {
		run.Status.QueuePosition = 0
		r.setAdmitted(run, metav1.ConditionFalse, burninv1alpha1.ReasonQueued,
			fmt.Sprintf("cancelled while queued behind %s; no hardware was tested", hold.behind))
		res, err := r.terminate(ctx, run, sinks, burninv1alpha1.RunCancelled)
		return false, res, err
	}

	if d := run.Spec.StartingDeadlineSeconds; d != nil && *d > 0 {
		waited := r.now().Sub(run.CreationTimestamp.Time)
		if waited >= time.Duration(*d)*time.Second {
			message := fmt.Sprintf(
				"refused: queued for %s behind %s, past startingDeadlineSeconds %d. "+
					"No hardware was tested here.",
				waited.Round(time.Second), hold.detail, *d)
			run.Status.QueuePosition = 0
			r.setAdmitted(run, metav1.ConditionFalse, burninv1alpha1.ReasonStartingDeadlineExceeded, message)
			res, err := r.refuse(ctx, run, sinks, message)
			return false, res, err
		}
	}

	message := hold.waiting(ahead)
	prev := apimeta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunAdmitted)
	unchanged := run.Status.QueuePosition == int32(ahead) &&
		run.Status.Phase == burninv1alpha1.RunPending &&
		prev != nil && prev.Reason == burninv1alpha1.ReasonQueued &&
		prev.Message == clampConditionMessage(message)
	if !unchanged {
		log.FromContext(ctx).Info(hold.logMsg, append([]any{"run", run.Name, "position", ahead}, hold.logKV...)...)
		run.Status.Phase = burninv1alpha1.RunPending
		run.Status.QueuePosition = int32(ahead)
		run.Status.ObservedGeneration = run.Generation
		r.setAdmitted(run, metav1.ConditionFalse, burninv1alpha1.ReasonQueued, message)
		if err := r.Status().Update(ctx, run); err != nil {
			return false, ctrl.Result{}, err
		}
	}

	wake := queuePollInterval
	if d := run.Spec.StartingDeadlineSeconds; d != nil && *d > 0 {
		if left := run.CreationTimestamp.Add(time.Duration(*d) * time.Second).Sub(r.now()); left > 0 && left < wake {
			wake = left
		}
	}
	return false, ctrl.Result{RequeueAfter: wake}, nil
}

// queued resolves spec.admission.
func queued(run *burninv1alpha1.BurnInRun) bool {
	return run.Spec.Admission == burninv1alpha1.AdmissionQueue
}

// forced resolves spec.force.
func forced(run *burninv1alpha1.BurnInRun) bool {
	return run.Spec.Force != nil && *run.Spec.Force
}
