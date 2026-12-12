package controller

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// DeliveryOutbox takes sink delivery out of the reconcile loop.
//
// THE PROBLEM IT SOLVES. Delivery used to run inline in the run controller's
// single worker, under a 15 s budget shared across every sink a profile named.
// A black-holed webhook therefore cost every reconcile that delivered anything
// up to 15 s, and since there is one worker, it cost every OTHER run's
// reconcile too: a deadline sweep, a cordon release or a pod kill on an
// unrelated run waited behind somebody's slow ingest endpoint.
//
// Now reconcile builds the envelope (cheap, in memory) and Submits it. A small
// pool of workers does the network I/O, each attempt bounded on its own, with
// per-delivery exponential backoff between attempts. Reconcile never waits on
// a sink.
//
// WHAT IS DURABLE AND WHAT IS NOT. The queue is in memory; what makes a
// delivery survive a manager restart is a small marker on the RUN, re-Submitted
// by its reconcile until the outbox reports how it settled:
//
//   - the terminal envelope: the pending-terminal-delivery annotation, which
//     reconcileTerminal keeps re-Submitting;
//   - the latest checkpoint: the pending-checkpoint-delivery annotation, one
//     sequence number, which step replays (see replayCheckpoint);
//   - the Running phase change and every TestCompleted: status.pendingDeliveries,
//     written in the same status write as the result each one announces, and
//     replayed by step (see replayPendingDeliveries) until it settles. The
//     verdict supersedes what is still owed there, since the terminal envelope
//     carries every result.
//
// A new manager starts with an empty queue, reconciles every run, and the
// markers put back exactly what was owed.
//
// WHAT STOPS IT TRYING. A permanent failure (a 4xx, a refused transport
// policy) is tried once. A transient one is retried with backoff until it
// lands or until MaxAge has passed since the delivery became owed — measured
// from durable state (the run's finishedAt, the checkpoint's window), so a
// restart does not reset the clock. Giving up is never silent: it settles as
// deliveryExpired, which the run records as a condition and an Event. A
// per-sink circuit breaker (outbox_breaker.go) stops a dead sink from eating
// the workers in the meantime.
//
// Delivery state is recorded in three places: on the outbox entry (which
// reconcileTerminal reads back), on the BurnInSink's status (lastDelivery /
// lastError, as before), and in the log.
type DeliveryOutbox struct {
	// Client reads BurnInSinks and token Secrets and writes sink status.
	Client client.Client
	// Policy is the operator's transport policy for webhook sinks.
	Policy sink.TransportPolicy
	// Log receives delivery failures. The zero Logger discards.
	Log logr.Logger
	// Wake asks for a run to be reconciled. Called when a TERMINAL delivery
	// settles, so the run clears its pending marker without waiting out
	// terminalDeliveryRetryInterval. Nil is tolerated.
	Wake func(types.NamespacedName)
	// Now is the clock for sink status timestamps. Nil means time.Now.
	Now func() time.Time

	// Recorder emits the circuit breaker's Events on the BurnInSink. Nil is
	// tolerated: the sink's CircuitOpen condition still carries the state.
	Recorder record.EventRecorder
	// Metrics receives queue depth, attempts, failures and breaker state. Nil
	// records nothing.
	Metrics *OutboxMetrics

	// Workers is the number of concurrent deliveries. Zero means 4.
	Workers int
	// Capacity bounds the number of entries held. Zero means 4096. A Submit
	// beyond it is refused; for a terminal envelope that only defers it to
	// the run's next retry pass.
	Capacity int
	// AttemptTimeout bounds ONE attempt to ONE sink. Zero means 15 s.
	AttemptTimeout time.Duration
	// MaxAttempts bounds attempts per Submit. Zero means 6. A terminal
	// envelope that exhausts them is reported back as a retryable failure and
	// re-Submitted by reconcileTerminal; nothing else is retried further.
	MaxAttempts int
	// BaseBackoff and MaxBackoff shape the per-delivery exponential backoff.
	// Zero means 2 s and 2 min.
	BaseBackoff, MaxBackoff time.Duration
	// MaxAge is how long a delivery may stay owed, counted from when it became
	// owed, before a transient failure gives it up for good. Zero means 24 h.
	MaxAge time.Duration
	// BreakerThreshold is how many consecutive transient failures open a
	// sink's circuit breaker. Zero means 5; negative disables the breaker.
	BreakerThreshold int
	// BreakerCooldown is how long an open breaker pauses a sink before one
	// probe is let through. Zero means 1 min.
	BreakerCooldown time.Duration

	once     sync.Once
	mu       sync.Mutex
	jobs     map[string]*outboxJob
	breakers map[string]*circuitBreaker
	queue    workqueue.TypedRateLimitingInterface[string]
}

// deliveryState is what the outbox knows about one Submitted delivery.
type deliveryState int

const (
	// deliveryPending is queued, in flight, or waiting out a backoff.
	deliveryPending deliveryState = iota
	// deliveryDelivered: the sink accepted it.
	deliveryDelivered
	// deliveryFailedPermanent: retrying cannot help (a 4xx, a refused
	// transport policy, a misconfigured sink).
	deliveryFailedPermanent
	// deliveryFailedRetryable: MaxAttempts ran out on transient failures.
	// Submitting again starts a fresh round.
	deliveryFailedRetryable
	// deliveryRefused: the outbox is at Capacity and did not take it.
	deliveryRefused
	// deliveryExpired: still failing transiently after MaxAge. Given up for
	// good; Submitting the same envelope again does not restart it.
	deliveryExpired
)

type outboxJob struct {
	run      types.NamespacedName
	sinkName string
	env      *contract.Envelope
	// tracked jobs keep their outcome for the caller to read back; untracked
	// ones are forgotten as soon as they settle.
	tracked   bool
	state     deliveryState
	attempts  int
	settledAt time.Time
	// since is when the delivery became owed; MaxAge counts from it.
	since time.Time
}

// settledRetention is how long a tracked outcome is kept for its run to read.
// reconcileTerminal reads it within one pass of being woken; an hour covers a
// slow or restarting manager several times over and still bounds the map.
const settledRetention = time.Hour

func (o *DeliveryOutbox) init() {
	o.once.Do(func() {
		base, maxB := o.BaseBackoff, o.MaxBackoff
		if base <= 0 {
			base = 2 * time.Second
		}
		if maxB <= 0 {
			maxB = 2 * time.Minute
		}
		o.jobs = map[string]*outboxJob{}
		o.breakers = map[string]*circuitBreaker{}
		o.queue = workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](base, maxB),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "sink-delivery"})
	})
}

func (o *DeliveryOutbox) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *DeliveryOutbox) workers() int {
	if o.Workers > 0 {
		return o.Workers
	}
	return 4
}

func (o *DeliveryOutbox) capacity() int {
	if o.Capacity > 0 {
		return o.Capacity
	}
	return 4096
}

func (o *DeliveryOutbox) attemptTimeout() time.Duration {
	if o.AttemptTimeout > 0 {
		return o.AttemptTimeout
	}
	return deliveryTimeout
}

func (o *DeliveryOutbox) maxAge() time.Duration {
	if o.MaxAge > 0 {
		return o.MaxAge
	}
	return 24 * time.Hour
}

func (o *DeliveryOutbox) expired(j *outboxJob) bool {
	return o.now().Sub(j.since) >= o.maxAge()
}

func (o *DeliveryOutbox) maxAttempts() int {
	if o.MaxAttempts > 0 {
		return o.MaxAttempts
	}
	return 6
}

// outboxKey identifies one delivery. It carries the run's UID, so a run
// deleted and recreated under the same name never reads its predecessor's
// outcome. Checkpoints share ONE key per run and sink: each carries the whole
// cumulative state, so a newer one replaces an older one still waiting rather
// than queueing behind it.
func outboxKey(run *burninv1alpha1.BurnInRun, sinkName string, reason contract.Reason, eventKey string) string {
	k := run.Namespace + "/" + run.Name + "/" + string(run.UID) + "/" + sinkName + "/" + string(reason)
	if reason != contract.ReasonCheckpoint {
		k += "/" + eventKey
	}
	return k
}

// Submit hands a delivery to the outbox and reports what is known about it.
// It never blocks on the network.
//
// since is when the delivery became owed, for MaxAge; zero means now. Callers
// pass a time derived from durable state where there is one, so a restart
// does not hand a dead sink a fresh MaxAge.
//
// A key already pending has its envelope replaced (the newest snapshot wins)
// and stays pending. A tracked key that has settled reports how, unless the
// envelope is a different delivery (a newer checkpoint under the same key),
// which starts fresh; one that ran out of attempts is started over.
func (o *DeliveryOutbox) Submit(key string, run types.NamespacedName, sinkName string, env *contract.Envelope, tracked bool, since time.Time) deliveryState {
	o.init()
	o.mu.Lock()
	defer o.mu.Unlock()
	defer o.updateDepthLocked()
	o.sweepLocked()
	if since.IsZero() {
		since = o.now()
	}

	if j, ok := o.jobs[key]; ok {
		switch {
		case j.state == deliveryPending:
			if j.env.DeliveryID != env.DeliveryID {
				j.since = since
			}
			j.env = env
			j.tracked = j.tracked || tracked
			return deliveryPending
		case j.state == deliveryFailedRetryable || j.env.DeliveryID != env.DeliveryID:
			j.env, j.state, j.attempts, j.settledAt, j.since = env, deliveryPending, 0, time.Time{}, since
			j.tracked = j.tracked || tracked
			o.queue.Forget(key)
			o.queue.Add(key)
			return deliveryPending
		default:
			return j.state
		}
	}
	if len(o.jobs) >= o.capacity() {
		o.Log.Info("delivery outbox is full; delivery refused", "sink", sinkName,
			"run", run.String(), "reason", string(env.Reason), "capacity", o.capacity())
		return deliveryRefused
	}
	o.jobs[key] = &outboxJob{run: run, sinkName: sinkName, env: env, tracked: tracked, since: since}
	o.queue.Add(key)
	return deliveryPending
}

// Peek reports what the outbox holds for key, without changing it. ok is
// false when it holds nothing: never Submitted, forgotten, or lost with a
// previous manager.
func (o *DeliveryOutbox) Peek(key string) (state deliveryState, ok bool) {
	o.init()
	o.mu.Lock()
	defer o.mu.Unlock()
	j, ok := o.jobs[key]
	if !ok {
		return deliveryPending, false
	}
	return j.state, true
}

// Drop forgets a delivery that is no longer owed — a checkpoint once its run
// has reached a verdict, which supersedes it. One already in flight finishes
// its attempt and is then discarded.
func (o *DeliveryOutbox) Drop(key string) {
	o.init()
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.jobs[key]; ok {
		delete(o.jobs, key)
		o.queue.Forget(key)
		o.updateDepthLocked()
	}
}

// updateDepthLocked publishes how many deliveries have not settled.
func (o *DeliveryOutbox) updateDepthLocked() {
	if o.Metrics == nil {
		return
	}
	n := 0
	for _, j := range o.jobs {
		if j.state == deliveryPending {
			n++
		}
	}
	o.Metrics.setDepth(n)
}

// sweepLocked forgets tracked outcomes nobody came back for.
func (o *DeliveryOutbox) sweepLocked() {
	cutoff := o.now().Add(-settledRetention)
	for k, j := range o.jobs {
		if j.state != deliveryPending && !j.settledAt.IsZero() && j.settledAt.Before(cutoff) {
			delete(o.jobs, k)
		}
	}
}

// Len is the number of entries held, pending or settled.
func (o *DeliveryOutbox) Len() int {
	o.init()
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.jobs)
}

// Start runs the workers until ctx is done. It satisfies manager.Runnable.
func (o *DeliveryOutbox) Start(ctx context.Context) error {
	o.init()
	var wg sync.WaitGroup
	for i := 0; i < o.workers(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o.processNext(ctx) {
			}
		}()
	}
	<-ctx.Done()
	o.queue.ShutDown()
	wg.Wait()
	return nil
}

func (o *DeliveryOutbox) processNext(ctx context.Context) bool {
	key, shutdown := o.queue.Get()
	if shutdown {
		return false
	}
	defer o.queue.Done(key)

	o.mu.Lock()
	j, ok := o.jobs[key]
	if !ok || j.state != deliveryPending {
		o.mu.Unlock()
		o.queue.Forget(key)
		return true
	}
	run, sinkName, env := j.run, j.sinkName, j.env
	admitted, wait, tr := o.admitLocked(run.Namespace, sinkName)
	if !admitted {
		// The sink's breaker is open. Waiting costs no attempt, but it does
		// age the delivery, and one owed for longer than MaxAge is given up
		// here rather than held behind a sink that never comes back.
		if o.expired(j) {
			o.expireLocked(key, j, fmt.Errorf("the sink's circuit breaker is open"))
		} else {
			if untilExpiry := j.since.Add(o.maxAge()).Sub(o.now()); untilExpiry < wait {
				wait = untilExpiry
			}
			o.queue.AddAfter(key, wait)
		}
		o.updateDepthLocked()
		o.mu.Unlock()
		return true
	}
	o.mu.Unlock()
	o.announce(ctx, tr)

	err := o.attempt(ctx, run.Namespace, sinkName, env)

	result := attemptSucceeded
	switch {
	case err == nil:
	case sink.IsPermanent(err):
		result = attemptPermanent
	case ctx.Err() != nil:
		result = attemptAborted
	default:
		result = attemptTransient
	}
	if result != attemptAborted {
		o.Metrics.attempt(run.Namespace, sinkName, [...]string{"success", "transient", "permanent"}[result])
	}

	o.mu.Lock()
	tr = o.recordLocked(run.Namespace, sinkName, result)
	o.settleAttemptLocked(key, env, err, result)
	o.updateDepthLocked()
	o.mu.Unlock()
	o.announce(ctx, tr)
	return true
}

// settleAttemptLocked decides what happens to a delivery after one attempt.
func (o *DeliveryOutbox) settleAttemptLocked(key string, env *contract.Envelope, err error, result attemptResult) {
	j, ok := o.jobs[key]
	if !ok {
		return // dropped while in flight
	}
	run, sinkName := j.run, j.sinkName
	j.attempts++
	switch {
	case result == attemptSucceeded && j.env.DeliveryID != env.DeliveryID:
		// Superseded while in flight (a newer checkpoint arrived): what landed
		// is already stale, so send the newer one straight away.
		j.attempts = 0
		o.queue.Forget(key)
		o.queue.Add(key)
	case result == attemptSucceeded:
		o.settleLocked(key, j, deliveryDelivered)
	case result == attemptPermanent:
		o.Log.Error(err, "delivery failed permanently", "sink", sinkName, "run", run.String(), "reason", string(env.Reason))
		o.Metrics.failure(run.Namespace, sinkName, "permanent")
		o.settleLocked(key, j, deliveryFailedPermanent)
	case result == attemptAborted:
		// Shutting down: leave it pending; the run's durable marker has the
		// next manager re-Submit it.
	case o.expired(j):
		o.expireLocked(key, j, err)
	case j.attempts >= o.maxAttempts():
		o.Log.Error(err, "delivery abandoned after retries", "sink", sinkName, "run", run.String(),
			"reason", string(env.Reason), "attempts", j.attempts)
		o.Metrics.failure(run.Namespace, sinkName, "exhausted")
		o.settleLocked(key, j, deliveryFailedRetryable)
	default:
		o.Log.V(1).Info("delivery failed; will retry", "sink", sinkName, "run", run.String(),
			"reason", string(env.Reason), "attempt", j.attempts, "error", err.Error())
		o.queue.AddRateLimited(key)
	}
}

// expireLocked gives a delivery up for good after MaxAge.
func (o *DeliveryOutbox) expireLocked(key string, j *outboxJob, cause error) {
	o.Log.Error(cause, "delivery given up: still failing after the maximum age", "sink", j.sinkName,
		"run", j.run.String(), "reason", string(j.env.Reason), "maxAge", o.maxAge().String(),
		"owedSince", j.since.UTC().Format(time.RFC3339))
	o.Metrics.failure(j.run.Namespace, j.sinkName, "expired")
	o.settleLocked(key, j, deliveryExpired)
}

// settleLocked records an outcome. Untracked jobs are forgotten; tracked ones
// are kept for their run to read and the run is woken to read it.
func (o *DeliveryOutbox) settleLocked(key string, j *outboxJob, state deliveryState) {
	o.queue.Forget(key)
	if !j.tracked {
		delete(o.jobs, key)
		return
	}
	j.state, j.settledAt = state, o.now()
	if o.Wake != nil {
		o.Wake(j.run)
	}
}

// attempt makes ONE bounded delivery attempt to one sink and records it on the
// sink's status. Retrying is the queue's job, not this function's.
func (o *DeliveryOutbox) attempt(ctx context.Context, namespace, sinkName string, env *contract.Envelope) error {
	ctx, cancel := context.WithTimeout(ctx, o.attemptTimeout())
	defer cancel()

	var s burninv1alpha1.BurnInSink
	if err := o.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: sinkName}, &s); err != nil {
		// Not found is transient: the sink may simply not have been created
		// yet, and its creation should not need a run restarted.
		return err
	}
	d, err := sink.Build(ctx, o.Client, &s, o.attemptTimeout(), o.Policy)
	if err == nil {
		err = sink.NewSender(d, sink.RetryPolicy{MaxAttempts: 1}).Send(ctx, env)
	}
	o.recordOnSink(ctx, namespace, sinkName, err)
	return err
}

// recordOnSink writes the attempt's outcome to the sink's status. Best-effort:
// several workers may be recording against the same sink, so a conflict is
// retried against a fresh read, and a failure that persists is only logged.
func (o *DeliveryOutbox) recordOnSink(ctx context.Context, namespace, sinkName string, deliveryErr error) {
	now := metav1.NewTime(o.now())
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var s burninv1alpha1.BurnInSink
		if err := o.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: sinkName}, &s); err != nil {
			return err
		}
		if deliveryErr != nil {
			s.Status.LastError = deliveryErr.Error()
		} else {
			s.Status.LastDelivery = &now
			s.Status.LastError = ""
		}
		return o.Client.Status().Update(ctx, &s)
	})
	if err != nil && !apierrors.IsNotFound(err) {
		o.Log.V(1).Info("could not record delivery on sink status", "sink", sinkName, "error", err.Error())
	}
}
