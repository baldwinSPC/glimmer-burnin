package controller

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Per-run envelope sequences (issue #1161).
//
// The outbox's workers deliver in parallel and retry with backoff, so a run's
// envelopes reach a receiver in any order: Passed before Running, a
// TestCompleted after the verdict. Each envelope therefore carries a sequence,
// strictly increasing per run, that a receiver orders by.
//
// A sequence is assigned ONCE, when the delivery becomes owed, and stored with
// the record of what is owed, so a retry and a replay after a restart carry
// the same one:
//
//   - Running and TestCompleted: on the status.pendingDeliveries entry;
//   - a checkpoint: status.checkpointDelivery;
//   - the terminal phase change: it is the last sequence the run assigns, so
//     it is status.deliverySequence once the run is terminal.
//
// status.deliverySequence is the run's counter. It rides the status write the
// caller makes anyway: the Running transition, the pass that harvested a
// result, the terminal write.

// deliverySequencer remembers the highest sequence this manager has handed
// out per run. The counter in status is the durable one; this covers a status
// write that was lost, or a pass that read a stale cache, after an envelope
// carrying the next number was already submitted. Without it the next pass
// would assign that number again to a different delivery, and a receiver
// that orders by sequence would read the second as stale.
type deliverySequencer struct {
	mu   sync.Mutex
	high map[types.UID]int64
}

// nextDeliverySequence assigns the run's next envelope sequence and records it
// in run.Status.DeliverySequence. The caller's status write persists it.
func (r *BurnInRunReconciler) nextDeliverySequence(run *burninv1alpha1.BurnInRun) int64 {
	s := &r.sequences
	s.mu.Lock()
	defer s.mu.Unlock()
	n := run.Status.DeliverySequence
	if h := s.high[run.UID]; h > n {
		n = h
	}
	n++
	run.Status.DeliverySequence = n
	if s.high == nil {
		s.high = map[types.UID]int64{}
	}
	s.high[run.UID] = n
	return n
}

// forgetDeliverySequence drops the in-memory high-water mark of a run that
// will assign no more: its terminal status is durable, or it is being deleted.
func (r *BurnInRunReconciler) forgetDeliverySequence(uid types.UID) {
	s := &r.sequences
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.high, uid)
}

// checkpointDeliverySequence is the envelope sequence of checkpoint n: the one
// already assigned to it, or a new one. assigned reports a new assignment,
// which the caller must persist.
func (r *BurnInRunReconciler) checkpointDeliverySequence(run *burninv1alpha1.BurnInRun, n int) (seq int64, assigned bool) {
	if cd := run.Status.CheckpointDelivery; cd != nil && cd.Checkpoint == int64(n) && cd.Sequence > 0 {
		return cd.Sequence, false
	}
	seq = r.nextDeliverySequence(run)
	run.Status.CheckpointDelivery = &burninv1alpha1.CheckpointDelivery{Checkpoint: int64(n), Sequence: seq}
	return seq, true
}

// owePassCheckpoint assigns the envelope sequence of the checkpoint this pass
// will deliver, before the pass's status write, so that write persists it and
// deliverCheckpoint finds it rather than needing a write of its own.
func (r *BurnInRunReconciler) owePassCheckpoint(run *burninv1alpha1.BurnInRun, p *plan, pass passResult) {
	if pass.checkpointed && len(p.Sinks) > 0 {
		r.checkpointDeliverySequence(run, r.checkpointSequence(run, p))
	}
}
