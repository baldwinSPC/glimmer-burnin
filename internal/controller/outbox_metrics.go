package controller

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// OutboxMetrics is the delivery outbox's Prometheus view: how much is waiting,
// how attempts went, which deliveries were given up on and why, and each
// sink's circuit breaker.
//
// Every series is per SINK (namespace, name), never per run: sinks are a small
// set of hand-made objects, while runs are created forever.
type OutboxMetrics struct {
	depth    prometheus.Gauge
	attempts *prometheus.CounterVec
	failures *prometheus.CounterVec
	breaker  *prometheus.GaugeVec
}

// Breaker state values exported by burnin_operator_sink_circuit_state.
const (
	breakerClosed   = 0
	breakerHalfOpen = 1
	breakerOpen     = 2
)

// NewOutboxMetrics builds the collectors. They are inert until registered.
func NewOutboxMetrics() *OutboxMetrics {
	return &OutboxMetrics{
		depth: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "burnin_operator_sink_outbox_depth",
			Help: "Deliveries held by the sink outbox that have not settled: queued, in flight, backing off, or waiting on an open circuit.",
		}),
		attempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "burnin_operator_sink_outbox_attempts_total",
			Help: "Delivery attempts made by the sink outbox, by sink and result (success, transient, permanent).",
		}, []string{"namespace", "sink", "result"}),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "burnin_operator_sink_outbox_failures_total",
			Help: "Deliveries the sink outbox stopped trying, by sink and reason (permanent, exhausted, expired).",
		}, []string{"namespace", "sink", "reason"}),
		breaker: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "burnin_operator_sink_circuit_state",
			Help: "Per-sink delivery circuit breaker: 0 closed, 1 half-open (one probe allowed), 2 open (deliveries paused).",
		}, []string{"namespace", "sink"}),
	}
}

// Register adds every collector to r. Registering the same collectors twice is
// not an error.
func (m *OutboxMetrics) Register(r prometheus.Registerer) error {
	for _, c := range []prometheus.Collector{m.depth, m.attempts, m.failures, m.breaker} {
		if err := r.Register(c); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				return err
			}
		}
	}
	return nil
}

// The methods below are nil-safe, so an outbox built without metrics (unit
// tests) needs no guard at each call site.

func (m *OutboxMetrics) setDepth(n int) {
	if m != nil {
		m.depth.Set(float64(n))
	}
}

func (m *OutboxMetrics) attempt(namespace, sinkName, result string) {
	if m != nil {
		m.attempts.WithLabelValues(namespace, sinkName, result).Inc()
	}
}

func (m *OutboxMetrics) failure(namespace, sinkName, reason string) {
	if m != nil {
		m.failures.WithLabelValues(namespace, sinkName, reason).Inc()
	}
}

func (m *OutboxMetrics) breakerState(namespace, sinkName string, state int) {
	if m != nil {
		m.breaker.WithLabelValues(namespace, sinkName).Set(float64(state))
	}
}
