package sink

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/metrics"
)

// A delivery that exhausts its retries is ONE failure on the operator's own
// metrics, not one per attempt, and a success is counted too, so a failure RATE
// is computable.
func TestSendCountsDeliveriesByResult(t *testing.T) {
	ok := testutil.ToFloat64(deliveries(metrics.DeliveryOK))
	bad := testutil.ToFloat64(deliveries(metrics.DeliverySendError))

	good := newTestSender(&stubDeliverer{}, RetryPolicy{MaxAttempts: 2, Base: time.Millisecond})
	if err := good.Send(context.Background(), testEnvelope()); err != nil {
		t.Fatal(err)
	}
	failing := newTestSender(&stubDeliverer{errs: []error{errors.New("a"), errors.New("b")}},
		RetryPolicy{MaxAttempts: 2, Base: time.Millisecond})
	if err := failing.Send(context.Background(), testEnvelope()); err == nil {
		t.Fatal("want an error")
	}

	if d := testutil.ToFloat64(deliveries(metrics.DeliveryOK)) - ok; d != 1 {
		t.Errorf("ok deliveries rose by %v, want 1", d)
	}
	if d := testutil.ToFloat64(deliveries(metrics.DeliverySendError)) - bad; d != 1 {
		t.Errorf("send_error rose by %v, want 1 (not one per retry)", d)
	}
}

func TestBuildFailureIsCountedAsABuildError(t *testing.T) {
	before := testutil.ToFloat64(deliveries(metrics.DeliveryBuildError))
	s := &burninv1alpha1.BurnInSink{}
	s.Spec.Type = burninv1alpha1.SinkWebhook // no webhook config: a permanent build error
	if _, err := Build(context.Background(), nil, s, time.Second, TransportPolicy{}); err == nil {
		t.Fatal("want a build error")
	}
	if d := testutil.ToFloat64(deliveries(metrics.DeliveryBuildError)) - before; d != 1 {
		t.Errorf("build_error rose by %v, want 1", d)
	}
}

func deliveries(result string) prometheus.Counter { return metrics.Operator.DeliveryCounter(result) }
