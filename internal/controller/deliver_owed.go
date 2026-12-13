package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Durable delivery of the Running phase change and of every TestCompleted
// (issue #635).
//
// The outbox's queue is in memory. The terminal envelope and the latest
// checkpoint already survived a manager restart through markers on the run;
// these two did not, so a restart (or a sink down for longer than one round
// of attempts) silently lost them. They are now recorded in
// status.pendingDeliveries, in the SAME status write as the result they
// announce, and replayed by step until the outbox reports them settled.

// conditionDeliveryPending says whether the run still owes its sinks an
// envelope recorded in status.pendingDeliveries.
const conditionDeliveryPending = "SinkDeliveryPending"

// maxPendingDeliveries bounds status.pendingDeliveries. A run whose sinks
// are down accumulates one entry per completed execution; past this many the
// oldest TestCompleted is no longer owed durably (it stays in the outbox,
// best-effort), and the terminal envelope still carries its result.
const maxPendingDeliveries = 128

// deliverOwed sends a Running phase change or a TestCompleted envelope.
//
// With an Outbox it is also recorded in status.pendingDeliveries until it
// settles at every sink. The caller writes status right after (the Running
// transition, or the pass that harvested the result), so the result and the
// debt to announce it become durable in ONE write: a manager restart in
// between cannot keep one and lose the other. step replays the list on the
// next manager (replayPendingDeliveries) under the same derived DeliveryID,
// so the redelivery is idempotent for a receiver.
func (r *BurnInRunReconciler) deliverOwed(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	reason contract.Reason,
	key string,
) bool {
	if len(sinks) == 0 {
		return true
	}
	i := pendingDeliveryIndex(run, reason, key)
	var seq int64
	if i >= 0 {
		seq = run.Status.PendingDeliveries[i].Sequence
	} else {
		// Owed from now: the caller's status write persists the sequence,
		// with the entry below when it is still owed after this Submit.
		seq = r.nextDeliverySequence(run)
	}
	if r.Outbox == nil {
		return r.deliver(ctx, run, sinks, reason, key, false, time.Time{}, seq).ok
	}
	since := r.now()
	if i >= 0 {
		since = run.Status.PendingDeliveries[i].Since.Time
	}
	out := r.deliver(ctx, run, sinks, reason, key, true, since, seq)
	switch {
	case !out.ok && !out.final():
		if i < 0 {
			r.owe(ctx, run, reason, key, since, seq)
		}
	case i >= 0:
		r.settleOwed(ctx, run, i, out)
	}
	applyDeliveryPendingCondition(run)
	return out.ok
}

// owe appends one entry to status.pendingDeliveries, evicting the oldest
// TestCompleted when the list is full.
func (r *BurnInRunReconciler) owe(ctx context.Context, run *burninv1alpha1.BurnInRun, reason contract.Reason, key string, since time.Time, seq int64) {
	pending := run.Status.PendingDeliveries
	if len(pending) >= maxPendingDeliveries {
		evict := 0
		for j, pd := range pending {
			if pd.Reason == string(contract.ReasonTestCompleted) {
				evict = j
				break
			}
		}
		msg := fmt.Sprintf("more than %d envelopes are owed to this run's sinks; %s %q is no longer replayed after "+
			"an operator restart (the terminal envelope carries its result)", maxPendingDeliveries,
			pending[evict].Reason, pending[evict].Key)
		log.FromContext(ctx).Info(msg)
		if r.Recorder != nil {
			r.Recorder.Event(run, corev1.EventTypeWarning, "DeliveryBacklogFull", msg)
		}
		pending = append(pending[:evict:evict], pending[evict+1:]...)
	}
	run.Status.PendingDeliveries = append(pending, burninv1alpha1.PendingDelivery{
		Reason:   string(reason),
		Key:      key,
		Since:    metav1.NewTime(since),
		Sequence: seq,
	})
}

// settleOwed removes entry i, which the outbox reports settled, and says so
// when it settled as a failure. Never silent, and never a verdict change.
func (r *BurnInRunReconciler) settleOwed(ctx context.Context, run *burninv1alpha1.BurnInRun, i int, out deliveryOutcome) {
	pd := run.Status.PendingDeliveries[i]
	rest := append(run.Status.PendingDeliveries[:i:i], run.Status.PendingDeliveries[i+1:]...)
	if len(rest) == 0 {
		rest = nil
	}
	run.Status.PendingDeliveries = rest
	if out.ok {
		return
	}
	why := "failed permanently"
	if out.expired > 0 {
		why = "was still failing past the outbox's maximum age (--sink-delivery-max-age)"
	}
	msg := fmt.Sprintf("%s %q was not delivered to every sink and %s; it will not be retried: "+
		"see the sink's status.lastError", pd.Reason, pd.Key, why)
	log.FromContext(ctx).Info(msg)
	if r.Recorder != nil {
		r.Recorder.Event(run, corev1.EventTypeWarning, "DeliveryFailed", msg)
	}
}

// replayPendingDeliveries reconciles status.pendingDeliveries with the
// outbox. An entry the outbox does not hold (a new manager, or a round that
// ran out of attempts) is Submitted again; one that has settled is removed,
// and the removal is written BEFORE the outbox forgets it, so a lost write
// costs at most one idempotent redelivery rather than a lost delivery.
func (r *BurnInRunReconciler) replayPendingDeliveries(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) error {
	if r.Outbox == nil || len(run.Status.PendingDeliveries) == 0 {
		return nil
	}
	var settled []burninv1alpha1.PendingDelivery
	for i := 0; i < len(run.Status.PendingDeliveries); {
		pd := run.Status.PendingDeliveries[i]
		reason := contract.Reason(pd.Reason)
		out, known := r.peekOwed(run, p.Sinks, reason, pd.Key)
		if !known {
			out = r.deliver(ctx, run, p.Sinks, reason, pd.Key, true, pd.Since.Time, pd.Sequence)
		}
		if !out.ok && !out.final() {
			i++
			continue
		}
		r.settleOwed(ctx, run, i, out)
		settled = append(settled, pd)
	}
	if len(settled) == 0 {
		return nil
	}
	applyDeliveryPendingCondition(run)
	if err := r.Status().Update(ctx, run); err != nil {
		return err
	}
	for _, pd := range settled {
		for _, name := range p.Sinks {
			r.Outbox.Drop(outboxKey(run, name, contract.Reason(pd.Reason), pd.Key))
		}
	}
	return nil
}

// peekOwed is deliver's outcome as the outbox already knows it, without
// building an envelope. known is false when any sink's entry is missing or
// ran out of attempts, either of which a Submit must restart.
func (r *BurnInRunReconciler) peekOwed(run *burninv1alpha1.BurnInRun, sinks []string, reason contract.Reason, key string) (deliveryOutcome, bool) {
	out := deliveryOutcome{ok: true}
	for _, name := range sinks {
		state, ok := r.Outbox.Peek(outboxKey(run, name, reason, key))
		if !ok {
			return out, false
		}
		switch state {
		case deliveryDelivered:
		case deliveryFailedPermanent:
			out.ok = false
		case deliveryExpired:
			out.ok = false
			out.expired++
		case deliveryPending:
			out.ok, out.retryable = false, true
		default:
			return out, false
		}
	}
	return out, true
}

// dropPendingDeliveries stops owing what status.pendingDeliveries lists: the
// run has reached a verdict, and the terminal envelope carries every result
// those would have announced. The outbox keeps trying them, best-effort, as
// it always did.
func dropPendingDeliveries(run *burninv1alpha1.BurnInRun) {
	run.Status.PendingDeliveries = nil
	applyDeliveryPendingCondition(run)
}

func pendingDeliveryIndex(run *burninv1alpha1.BurnInRun, reason contract.Reason, key string) int {
	for i, pd := range run.Status.PendingDeliveries {
		if pd.Reason == string(reason) && pd.Key == key {
			return i
		}
	}
	return -1
}

// applyDeliveryPendingCondition mirrors status.pendingDeliveries as a
// condition. A run that never owed anything gets none.
func applyDeliveryPendingCondition(run *burninv1alpha1.BurnInRun) {
	pending := run.Status.PendingDeliveries
	if len(pending) == 0 {
		if meta.FindStatusCondition(run.Status.Conditions, conditionDeliveryPending) == nil {
			return
		}
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionDeliveryPending,
			Status:             metav1.ConditionFalse,
			Reason:             "Settled",
			Message:            "no Running or TestCompleted envelope is owed to a sink",
			ObservedGeneration: run.Generation,
		})
		return
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:   conditionDeliveryPending,
		Status: metav1.ConditionTrue,
		Reason: "Owed",
		Message: fmt.Sprintf("%d envelope(s) not yet accepted by every sink, the oldest owed since %s; "+
			"see the sinks' status.lastError and CircuitOpen condition", len(pending),
			pending[0].Since.UTC().Format(time.RFC3339)),
		ObservedGeneration: run.Generation,
	})
}
