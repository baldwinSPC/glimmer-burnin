package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// deliveryTimeout bounds one delivery attempt in the outbox, and the whole
// fan-out on the inline path (Outbox nil), where an unreachable sink must cost
// seconds, not minutes — redelivery is safe (derived DeliveryID) and the next
// reconcile retries.
const deliveryTimeout = 15 * time.Second

// deliverRetry is deliberately shallow on the inline path for the same reason:
// the durable retry mechanism there is the reconcile loop itself, not a long
// in-process backoff chain. The outbox has its own, longer, backoff.
var deliverRetry = sink.RetryPolicy{MaxAttempts: 2, Base: time.Second, Max: 2 * time.Second}

// deliverPhase announces a run's transition into a phase, including the
// terminal one. This is the delivery a consumer gates acceptance on.
func (r *BurnInRunReconciler) deliverPhase(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	phase burninv1alpha1.RunPhase,
) bool {
	return r.deliverOwed(ctx, run, sinks, contract.ReasonPhaseChanged, sink.PhaseKey(phase))
}

// conditionDeliveryFailed marks a terminal delivery that was given up on.
const conditionDeliveryFailed = "TerminalDeliveryFailed"

// deliverTerminal delivers a terminal phase and reports whether the caller may
// stop retrying: true when every sink accepted it, and ALSO true when the
// delivery has been given up on. A permanent failure (a size overflow, a
// misconfigured sink, a receiver's 4xx) cannot be fixed by sending the same
// envelope again, so requeueing every few minutes forever would only bury the
// cause; and a sink still failing transiently once the outbox's MaxAge has
// passed since the run finished is treated the same way, so a dead sink cannot
// hold the run (and its TTL) forever. The give-up is recorded on the run as a
// condition and an Event, and the verdict itself is untouched.
//
// With an Outbox the call does not wait for the network: false means "not yet",
// and the outbox wakes the run when the delivery settles. MaxAge counts from
// status.finishedAt, which is durable, so a manager restart does not reset it.
func (r *BurnInRunReconciler) deliverTerminal(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	phase burninv1alpha1.RunPhase,
) bool {
	var since time.Time
	if run.Status.FinishedAt != nil {
		since = run.Status.FinishedAt.Time
	}
	// The terminal phase change is the last delivery a run owes, so its
	// sequence is the last one the run assigned (terminate assigns it).
	out := r.deliver(ctx, run, sinks, contract.ReasonPhaseChanged, sink.PhaseKey(phase), true, since,
		run.Status.DeliverySequence)
	if out.ok || !out.final() {
		return out.ok
	}
	reason := "PermanentSinkError"
	msg := fmt.Sprintf("terminal %s delivery failed permanently and will not be retried: see the sink's status.lastError", phase)
	if out.expired > 0 {
		reason = "DeliveryMaxAgeExceeded"
		msg = fmt.Sprintf("terminal %s delivery was given up after still failing past the outbox's maximum age "+
			"(--sink-delivery-max-age) and will not be retried: see the sink's status.lastError and CircuitOpen condition", phase)
	}
	log.FromContext(ctx).Error(errors.New(msg), "giving up on terminal delivery", "phase", string(phase))
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionDeliveryFailed,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: run.Generation,
	})
	if err := r.Status().Update(ctx, run); err != nil {
		log.FromContext(ctx).V(1).Info("could not record the abandoned delivery on the run", "error", err.Error())
	}
	if r.Recorder != nil {
		r.Recorder.Event(run, corev1.EventTypeWarning, "TerminalDeliveryFailed", msg)
	}
	return true
}

// deliverTestCompleted announces one execution reaching a verdict. The key is
// "<test>/<node>" for a per-node execution and the bare test name for a result
// that covers no single node, so two nodes finishing the same test cannot
// dedupe away against each other.
func (r *BurnInRunReconciler) deliverTestCompleted(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	key string,
) bool {
	return r.deliverOwed(ctx, run, sinks, contract.ReasonTestCompleted, sink.TestKey(key))
}

// deliverCheckpoint sends the cumulative mid-run snapshot.
//
// It is the delivery that makes a multi-day soak legible from outside: without
// it a consumer sees the Running transition and then nothing at all until the
// verdict, and cannot distinguish a run that is soaking from one that is
// wedged. The envelope carries every result recorded so far, in-flight ones
// included, with their latest parsed metrics — evidence, not a verdict, and no
// threshold has been applied to any of it.
//
// A checkpoint that does not land is superseded by the next one, since each
// carries the whole cumulative state; a newer one replaces an older one still
// waiting in the outbox rather than queueing behind it.
//
// With an Outbox the latest undelivered sequence is also kept on the run, in
// pendingCheckpointAnnotation(), so a manager restart does not lose it: the new
// manager's first pass over the run replays it (replayCheckpoint). The marker
// is one integer, overwritten in place, and cleared once the checkpoint has
// settled — so it cannot grow with the run.
func (r *BurnInRunReconciler) deliverCheckpoint(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	sequence int,
) bool {
	if len(sinks) == 0 {
		return true
	}
	seq, assigned := r.checkpointDeliverySequence(run, sequence)
	if assigned {
		// Every call site has already written this pass's status, so a new
		// assignment needs its own write: written BEFORE the envelope is
		// submitted, so a replay after a restart carries the same sequence.
		// A failed write is not fatal; the in-memory high-water mark still
		// keeps the next assignment above it.
		if err := r.Status().Update(ctx, run); err != nil {
			log.FromContext(ctx).V(1).Info("could not record the checkpoint's delivery sequence", "error", err.Error())
		}
	}
	if r.Outbox == nil {
		return r.deliver(ctx, run, sinks, contract.ReasonCheckpoint, sink.CheckpointKey(sequence), false, time.Time{}, seq).ok
	}
	out := r.deliver(ctx, run, sinks, contract.ReasonCheckpoint, sink.CheckpointKey(sequence),
		true, checkpointOwedSince(run, sequence), seq)

	want, mark := strconv.Itoa(sequence), true
	if out.ok || out.final() {
		mark = false
		if !out.ok {
			// Never silent: the sink's status and the log already say why;
			// the run says that this one checkpoint was not delivered.
			msg := fmt.Sprintf("checkpoint %d was not delivered to every sink and will not be retried; "+
				"the next checkpoint or the verdict carries the same cumulative state", sequence)
			log.FromContext(ctx).Info(msg)
			if r.Recorder != nil {
				r.Recorder.Event(run, corev1.EventTypeWarning, "CheckpointDeliveryFailed", msg)
			}
		}
	}
	cur, has := run.Annotations[pendingCheckpointAnnotation()]
	if mark == has && (!mark || cur == want) {
		return out.ok
	}
	if mark {
		if run.Annotations == nil {
			run.Annotations = map[string]string{}
		}
		run.Annotations[pendingCheckpointAnnotation()] = want
	} else {
		delete(run.Annotations, pendingCheckpointAnnotation())
	}
	if err := r.updateKeepingStatus(ctx, run); err != nil {
		// Not fatal: the delivery itself is queued. A lost marker only costs
		// this checkpoint's survival across a restart, and the next pass or
		// checkpoint writes it again.
		log.FromContext(ctx).V(1).Info("could not record the pending checkpoint on the run", "error", err.Error())
	}
	return out.ok
}

// replayCheckpoint re-Submits the checkpoint a run's marker says is still
// owed. After a manager restart the outbox is empty and this is what puts the
// checkpoint back; otherwise the Submit finds it already queued (and only
// refreshes its envelope) or settled, and the marker is cleared.
func (r *BurnInRunReconciler) replayCheckpoint(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) {
	v, ok := run.Annotations[pendingCheckpointAnnotation()]
	if !ok || r.Outbox == nil {
		return
	}
	seq, err := strconv.Atoi(v)
	if err != nil || seq < 0 {
		delete(run.Annotations, pendingCheckpointAnnotation())
		if err := r.updateKeepingStatus(ctx, run); err != nil {
			log.FromContext(ctx).V(1).Info("could not clear a malformed checkpoint marker", "error", err.Error())
		}
		return
	}
	r.deliverCheckpoint(ctx, run, p.Sinks, seq)
}

// dropCheckpoints forgets any checkpoint a terminal run still has queued: the
// terminal envelope supersedes it, and one landing after the verdict would
// put a stale snapshot back next to it.
func (r *BurnInRunReconciler) dropCheckpoints(run *burninv1alpha1.BurnInRun, sinks []string) {
	delete(run.Annotations, pendingCheckpointAnnotation())
	if r.Outbox == nil {
		return
	}
	for _, name := range sinks {
		r.Outbox.Drop(outboxKey(run, name, contract.ReasonCheckpoint, ""))
	}
}

// checkpointOwedSince is when checkpoint sequence became owed: the start of
// its window, derived from the run's start and the pinned plan's interval —
// durable state, so the outbox's MaxAge survives a restart. Zero (meaning
// "now") when it cannot be derived.
func checkpointOwedSince(run *burninv1alpha1.BurnInRun, sequence int) time.Time {
	p, ok, err := loadPlan(run)
	if err != nil || !ok || p == nil || run.Status.StartedAt == nil {
		return time.Time{}
	}
	interval := p.checkpointInterval()
	if interval <= 0 {
		return time.Time{}
	}
	return run.Status.StartedAt.Add(time.Duration(sequence) * interval)
}

// deliveryOutcome is what deliver knows about one envelope across its sinks.
type deliveryOutcome struct {
	// ok: every sink accepted it.
	ok bool
	// retryable: at least one sink may still accept it.
	retryable bool
	// expired counts sinks the outbox gave up on after MaxAge; the rest of
	// the failures were permanent.
	expired int
}

// final reports a failure that no retry will change.
func (o deliveryOutcome) final() bool { return !o.ok && !o.retryable }

// deliver builds the envelope for (reason, eventKey) and sends it to every
// named sink. It reports whether EVERY sink accepted it and, when not, whether
// every failure was permanent (so retrying is pointless). Failures are
// recorded on the sink's status and logged, never fatal to the run: a broken
// webhook must not stop hardware acceptance, and the derived DeliveryID makes
// the eventual redelivery safe.
//
// With an Outbox the envelope is Submitted, one entry per sink, and the answer
// is what the outbox knows so far: a pending delivery is "not ok, retryable".
// tracked asks the outbox to keep the outcome for a later call to read back;
// the terminal envelope and checkpoints need that. since is when the delivery
// became owed (zero: now), for the outbox's MaxAge. seq is the envelope's
// per-run sequence, assigned when the delivery became owed and stored with
// the record of it (see delivery_sequence.go); zero sends none. With no Outbox (unit
// tests, and any caller that has not wired one) delivery happens inline, as
// it always did.
func (r *BurnInRunReconciler) deliver(
	ctx context.Context,
	run *burninv1alpha1.BurnInRun,
	sinks []string,
	reason contract.Reason,
	eventKey string,
	tracked bool,
	since time.Time,
	seq int64,
) deliveryOutcome {
	if len(sinks) == 0 {
		return deliveryOutcome{ok: true}
	}
	logger := log.FromContext(ctx)
	// A large run's settled detail is in its BurnInResult records, not its
	// status; the envelope carries it either way. One decode for both readings, or none when the reconcile already holds
	// the plan (issue #636).
	pinned := pinnedPlanFor(ctx, run)
	env := sink.EnvelopeFor(r.withRecordedDetail(ctx, run), run.Spec.ProfileRef, reason, eventKey, r.now(), r.Cluster,
		baselineFrom(run, pinned), progressFrom(run, pinned))
	env.Sequence = seq

	if r.Outbox != nil {
		out := deliveryOutcome{ok: true}
		nn := types.NamespacedName{Namespace: run.Namespace, Name: run.Name}
		for _, name := range sinks {
			switch r.Outbox.Submit(outboxKey(run, name, reason, eventKey), nn, name, env, tracked, since) {
			case deliveryDelivered:
			case deliveryFailedPermanent:
				out.ok = false
			case deliveryExpired:
				out.ok = false
				out.expired++
			default:
				out.ok, out.retryable = false, true
			}
		}
		return out
	}

	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()

	allOK := true
	retryable := false
	for _, name := range sinks {
		var s burninv1alpha1.BurnInSink
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: name}, &s); err != nil {
			logger.Error(err, "sink not found — delivery dropped for this transition", "sink", name)
			allOK = false
			retryable = true
			continue
		}

		d, err := sink.Build(ctx, r.Client, &s, deliveryTimeout, r.SinkPolicy)
		if err == nil {
			err = sink.NewSender(d, deliverRetry).Send(ctx, env)
		}

		// Record the attempt on the sink so an operator can see delivery
		// health without reading controller logs. Best-effort: a status
		// conflict here must not fail the run's own reconcile.
		now := metav1.NewTime(r.now())
		if err != nil {
			logger.Error(err, "delivery failed", "sink", name, "reason", string(reason))
			s.Status.LastError = err.Error()
			allOK = false
			if !sink.IsPermanent(err) {
				retryable = true
			}
		} else {
			s.Status.LastDelivery = &now
			s.Status.LastError = ""
		}
		if statusErr := r.Status().Update(ctx, &s); statusErr != nil {
			logger.V(1).Info("could not record delivery on sink status", "sink", name, "error", statusErr.Error())
		}
	}
	return deliveryOutcome{ok: allOK, retryable: retryable}
}

// pinnedBaseline reports whether the run that EXECUTED applied no gates, read
// from the pinned plan rather than from the live spec.
//
// `baseline` is the field that says a run MEASURED rather than certified, and
// docs/sinks.md promises flatly that "true here is a reliable claim that nothing
// was gated". Reading spec.baseline at delivery time made that a claim about the
// object's state at the moment the envelope was built, not about the run that
// was executed: clearing the flag on a live run turned every subsequent envelope
// — including the terminal one a consumer archives — into a certification of a
// sweep that applied no thresholds at all. The run still delivers phase Passed,
// so a control plane gating admission on "the last run passed" would then admit
// a fleet nobody measured.
//
// The plan is pinned at start precisely so a mid-run edit cannot change what an
// execution MEANT; this is the same rule applied to what it REPORTS.
//
// A run with no readable plan has not started executing, so its spec is still
// the only statement of intent there is, and it is the honest fallback.
func pinnedBaseline(run *burninv1alpha1.BurnInRun) bool {
	return baselineFrom(run, pinnedPlanFor(context.Background(), run))
}

// baselineFrom is pinnedBaseline over a plan already decoded; nil means the run
// has no readable plan.
func baselineFrom(run *burninv1alpha1.BurnInRun, p *plan) bool {
	if p != nil {
		return p.Baseline
	}
	return run.Spec.Baseline != nil && *run.Spec.Baseline
}

// pinnedProgress is the run's planned executions and the nodes under test, read
// from the pinned plan. A run with no readable plan has planned nothing yet, and
// the envelope then carries no progress at all: an absent field is how a
// consumer reads "not observed", where a zero would read as an empty plan.
func pinnedProgress(run *burninv1alpha1.BurnInRun) *contract.Progress {
	return progressFrom(run, pinnedPlanFor(context.Background(), run))
}

// progressFrom is pinnedProgress over a plan already decoded.
func progressFrom(run *burninv1alpha1.BurnInRun, p *plan) *contract.Progress {
	if p == nil {
		return nil
	}
	planned := 0
	for _, t := range p.Tests {
		planned += len(executionUnits(p, t))
	}
	if planned == 0 {
		return nil
	}
	running := map[string]bool{}
	for _, res := range run.Status.Results {
		if res.Phase != burninv1alpha1.RunRunning {
			continue
		}
		for _, n := range res.Nodes {
			running[n] = true
		}
	}
	var current []string
	for _, n := range p.Targets {
		if running[n] {
			current = append(current, n)
		}
	}
	return &contract.Progress{
		PlannedExecutions: int32(planned),
		Nodes:             append([]string(nil), p.Targets...),
		CurrentNodes:      current,
	}
}
