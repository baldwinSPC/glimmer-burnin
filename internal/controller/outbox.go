package controller

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
// WHAT IS DURABLE AND WHAT IS NOT. The queue is in memory, on purpose: the one
// delivery that must not be lost — the terminal envelope — is already made
// durable by the run's pending-terminal-delivery annotation, which
// reconcileTerminal keeps re-Submitting until the outbox reports it landed or
// failed permanently. Everything else is best-effort by contract (a missed
// Running or TestCompleted is superseded by the cumulative envelopes after it),
// so a restart losing the queue loses nothing a consumer was promised.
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

	once  sync.Once
	mu    sync.Mutex
	jobs  map[string]*outboxJob
	queue workqueue.TypedRateLimitingInterface[string]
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
// A key already pending has its envelope replaced (the newest snapshot wins)
// and stays pending. A tracked key that has settled reports how; one that ran
// out of attempts is started over.
func (o *DeliveryOutbox) Submit(key string, run types.NamespacedName, sinkName string, env *contract.Envelope, tracked bool) deliveryState {
	o.init()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sweepLocked()

	if j, ok := o.jobs[key]; ok {
		switch j.state {
		case deliveryPending:
			j.env = env
			j.tracked = j.tracked || tracked
			return deliveryPending
		case deliveryFailedRetryable:
			j.env, j.state, j.attempts, j.settledAt = env, deliveryPending, 0, time.Time{}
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
	o.jobs[key] = &outboxJob{run: run, sinkName: sinkName, env: env, tracked: tracked}
	o.queue.Add(key)
	return deliveryPending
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
	o.mu.Unlock()

	err := o.attempt(ctx, run.Namespace, sinkName, env)

	o.mu.Lock()
	defer o.mu.Unlock()
	j, ok = o.jobs[key]
	if !ok {
		return true
	}
	j.attempts++
	switch {
	case err == nil && j.env.DeliveryID != env.DeliveryID:
		// Superseded while in flight (a newer checkpoint arrived): what landed
		// is already stale, so send the newer one straight away.
		j.attempts = 0
		o.queue.Forget(key)
		o.queue.Add(key)
		return true
	case err == nil:
		o.settleLocked(key, j, deliveryDelivered)
	case sink.IsPermanent(err):
		o.Log.Error(err, "delivery failed permanently", "sink", sinkName, "run", run.String(), "reason", string(env.Reason))
		o.settleLocked(key, j, deliveryFailedPermanent)
	case ctx.Err() != nil:
		// Shutting down: leave it pending; a terminal one is re-Submitted by
		// the next manager, everything else is best-effort.
		return true
	case j.attempts >= o.maxAttempts():
		o.Log.Error(err, "delivery abandoned after retries", "sink", sinkName, "run", run.String(),
			"reason", string(env.Reason), "attempts", j.attempts)
		o.settleLocked(key, j, deliveryFailedRetryable)
	default:
		o.Log.V(1).Info("delivery failed; will retry", "sink", sinkName, "run", run.String(),
			"reason", string(env.Reason), "attempt", j.attempts, "error", err.Error())
		o.queue.AddRateLimited(key)
	}
	return true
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
