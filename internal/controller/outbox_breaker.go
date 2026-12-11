package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// conditionCircuitOpen is the BurnInSink condition carrying its breaker.
const conditionCircuitOpen = "CircuitOpen"

// circuitBreaker is one sink's delivery breaker.
//
// WHY. Per-delivery backoff alone still sends every queued delivery to a sink
// that is down: with a hundred runs checkpointing, a dead endpoint costs a
// hundred timeouts per backoff round, all of them on the outbox's few workers,
// and the healthy sinks queue behind them. The breaker makes a dead sink cost
// ONE attempt per cooldown instead.
//
// Closed: deliveries flow. BreakerThreshold consecutive TRANSIENT failures
// (unreachable, timeout, 5xx) open it. Open: nothing is sent; deliveries wait,
// not counting attempts, until the cooldown passes. Half-open: exactly one
// delivery is let through as a probe; success closes the breaker, a transient
// failure opens it again for another cooldown.
//
// A PERMANENT failure (a 4xx, a refused transport policy) neither trips nor
// resets it: the receiver answered, or was never contacted, so it says nothing
// about whether the endpoint is reachable.
type circuitBreaker struct {
	state    int
	failures int
	openedAt time.Time
	probing  bool
}

// breakerTransition is a state change to announce outside the outbox's lock.
type breakerTransition struct {
	namespace, sink string
	to              int
	failures        int
	reopenAt        time.Time
}

func (o *DeliveryOutbox) breakerThreshold() int {
	if o.BreakerThreshold != 0 {
		return o.BreakerThreshold
	}
	return 5
}

func (o *DeliveryOutbox) breakerCooldown() time.Duration {
	if o.BreakerCooldown > 0 {
		return o.BreakerCooldown
	}
	return time.Minute
}

func (o *DeliveryOutbox) breakerLocked(namespace, sinkName string) *circuitBreaker {
	k := namespace + "/" + sinkName
	b, ok := o.breakers[k]
	if !ok {
		b = &circuitBreaker{}
		o.breakers[k] = b
	}
	return b
}

// admitLocked asks whether a delivery to the sink may be attempted now. When
// not, wait is how long until it is worth asking again.
func (o *DeliveryOutbox) admitLocked(namespace, sinkName string) (ok bool, wait time.Duration, tr *breakerTransition) {
	if o.breakerThreshold() < 0 {
		return true, 0, nil
	}
	b := o.breakerLocked(namespace, sinkName)
	switch b.state {
	case breakerOpen:
		elapsed := o.now().Sub(b.openedAt)
		if elapsed < o.breakerCooldown() {
			return false, o.breakerCooldown() - elapsed, nil
		}
		b.state, b.probing = breakerHalfOpen, true
		return true, 0, &breakerTransition{namespace: namespace, sink: sinkName, to: breakerHalfOpen, failures: b.failures}
	case breakerHalfOpen:
		if b.probing {
			return false, o.breakerCooldown(), nil
		}
		b.probing = true
		return true, 0, nil
	}
	return true, 0, nil
}

// attemptResult classifies one attempt for the breaker.
type attemptResult int

const (
	attemptSucceeded attemptResult = iota
	attemptTransient
	attemptPermanent
	attemptAborted // shutting down: says nothing about the sink
)

// recordLocked feeds one attempt's result to the sink's breaker.
func (o *DeliveryOutbox) recordLocked(namespace, sinkName string, res attemptResult) *breakerTransition {
	if o.breakerThreshold() < 0 {
		return nil
	}
	b := o.breakerLocked(namespace, sinkName)
	b.probing = false
	switch res {
	case attemptSucceeded:
		b.failures = 0
		if b.state != breakerClosed {
			b.state = breakerClosed
			return &breakerTransition{namespace: namespace, sink: sinkName, to: breakerClosed}
		}
	case attemptTransient:
		b.failures++
		if b.state == breakerHalfOpen || (b.state == breakerClosed && b.failures >= o.breakerThreshold()) {
			b.state, b.openedAt = breakerOpen, o.now()
			return &breakerTransition{namespace: namespace, sink: sinkName, to: breakerOpen,
				failures: b.failures, reopenAt: b.openedAt.Add(o.breakerCooldown())}
		}
	}
	return nil
}

// announce makes a breaker transition visible: the metric, the sink's
// CircuitOpen condition, an Event on the sink and the log. Called without the
// outbox's lock held, since it writes to the apiserver.
func (o *DeliveryOutbox) announce(ctx context.Context, tr *breakerTransition) {
	if tr == nil {
		return
	}
	o.Metrics.breakerState(tr.namespace, tr.sink, tr.to)

	cond := metav1.Condition{Type: conditionCircuitOpen}
	eventType := corev1.EventTypeNormal
	switch tr.to {
	case breakerOpen:
		cond.Status, cond.Reason = metav1.ConditionTrue, "Open"
		cond.Message = fmt.Sprintf("%d consecutive transient delivery failures; deliveries to this sink are paused until %s, then one is sent as a probe",
			tr.failures, tr.reopenAt.UTC().Format(time.RFC3339))
		eventType = corev1.EventTypeWarning
	case breakerHalfOpen:
		cond.Status, cond.Reason = metav1.ConditionTrue, "HalfOpen"
		cond.Message = "cooldown elapsed; one delivery is being sent as a probe"
	default:
		cond.Status, cond.Reason = metav1.ConditionFalse, "Closed"
		cond.Message = "deliveries to this sink are flowing"
	}
	o.Log.Info("sink circuit breaker "+cond.Reason, "sink", tr.sink, "namespace", tr.namespace, "message", cond.Message)

	nn := types.NamespacedName{Namespace: tr.namespace, Name: tr.sink}
	var s burninv1alpha1.BurnInSink
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := o.Client.Get(ctx, nn, &s); err != nil {
			return err
		}
		meta.SetStatusCondition(&s.Status.Conditions, cond)
		return o.Client.Status().Update(ctx, &s)
	})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			o.Log.V(1).Info("could not record the circuit breaker on sink status", "sink", tr.sink, "error", err.Error())
		}
		return
	}
	if o.Recorder != nil {
		o.Recorder.Event(&s, eventType, "Circuit"+cond.Reason, cond.Message)
	}
}
