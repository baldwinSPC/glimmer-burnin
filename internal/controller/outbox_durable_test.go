package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// switchableSink is a webhook receiver that answers 503 until told otherwise,
// and records every envelope it accepted.
type switchableSink struct {
	*httptest.Server
	healthy atomic.Bool
	hits    atomic.Int32
	mu      sync.Mutex
	got     []contract.Envelope
}

func newSwitchableSink(t *testing.T) *switchableSink {
	s := &switchableSink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		if !s.healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var env contract.Envelope
		_ = json.NewDecoder(r.Body).Decode(&env)
		s.mu.Lock()
		s.got = append(s.got, env)
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *switchableSink) checkpointSequences() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var seqs []int
	for _, e := range s.got {
		if e.Reason == contract.ReasonCheckpoint {
			seqs = append(seqs, int(e.CheckpointSequence))
		}
	}
	return seqs
}

func (h *harness) sinkCondition(name string) *metav1.Condition {
	h.t.Helper()
	var s burninv1alpha1.BurnInSink
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: name}, &s); err != nil {
		h.t.Fatal(err)
	}
	return meta.FindStatusCondition(s.Status.Conditions, conditionCircuitOpen)
}

// metricValue reads one series from a registry; -1 when it is absent.
func metricValue(t *testing.T, g prometheus.Gatherer, name string, labels map[string]string) float64 {
	t.Helper()
	fams, err := g.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
	series:
		for _, m := range f.GetMetric() {
			for k, v := range labels {
				found := false
				for _, l := range m.GetLabel() {
					found = found || (l.GetName() == k && l.GetValue() == v)
				}
				if !found {
					continue series
				}
			}
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue()
			}
			return m.GetCounter().GetValue()
		}
	}
	return -1
}

// drainEvents returns what a FakeRecorder has buffered so far, without
// closing it.
func drainEvents(r *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-r.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// A checkpoint that had not landed when the manager went away is not lost: the
// run carries its sequence in an annotation, and the new manager's first pass
// over the run puts it back into a fresh, empty outbox.
func TestOutbox_CheckpointSurvivesAManagerRestart(t *testing.T) {
	recv := newSwitchableSink(t)
	h := newHarness(t,
		gb10Node("spark-a"),
		checkpointingSoak("soak", 60),
		webhookSink("results", recv.URL),
		profile("acceptance", []string{"results"}, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	// The harness clock is fixed in the past; MaxAge must not be what this
	// test exercises.
	const forever = 100 * 365 * 24 * time.Hour

	first := &DeliveryOutbox{
		Client:      h.c,
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		BaseBackoff: time.Hour, MaxBackoff: time.Hour, // one attempt, then it waits
		MaxAge: forever,
	}
	h.r.Outbox = first
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = first.Start(ctx); close(stopped) }()

	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")
	h.logs[pod.Name] = "tflops=51.2\nmax_rel_error=0.001\n"
	h.nowVal = h.nowVal.Add(90 * time.Second)
	h.reconcile("run1")

	if got := h.run("run1").Annotations[pendingCheckpointAnnotation()]; got != "1" {
		t.Fatalf("pending checkpoint marker = %q, want \"1\" while the sink is down", got)
	}
	waitFor(t, "the first manager to try the sink", func() bool { return recv.hits.Load() > 0 })

	// The manager goes away with the checkpoint still owed, and the sink
	// recovers while nobody is running.
	stop()
	<-stopped
	recv.healthy.Store(true)

	woken := make(chan types.NamespacedName, 16)
	h.r = h.newReconciler()
	h.startOutbox(&DeliveryOutbox{
		Policy: sink.TransportPolicy{AllowPlainHTTP: true},
		MaxAge: forever,
		Wake:   func(nn types.NamespacedName) { woken <- nn },
	})
	h.reconcile("run1")
	waitFor(t, "the replayed checkpoint to land", func() bool {
		for _, s := range recv.checkpointSequences() {
			if s == 1 {
				return true
			}
		}
		return false
	})
	// Every tracked delivery that settles wakes the run (the replayed Running
	// envelope too, issue #635); a pass after the checkpoint's clears it.
	deadline := time.After(10 * time.Second)
	for {
		select {
		case <-woken:
		case <-deadline:
			t.Fatalf("the checkpoint landed but the run still marks %q pending",
				h.run("run1").Annotations[pendingCheckpointAnnotation()])
		}
		h.reconcile("run1")
		if _, pending := h.run("run1").Annotations[pendingCheckpointAnnotation()]; !pending {
			break
		}
	}
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunRunning {
		t.Errorf("phase = %q; replaying a checkpoint must not move the run", got)
	}
}

// The verdict supersedes a checkpoint still owed: reaching a terminal phase
// clears the marker, so nothing replays a stale snapshot after the verdict.
func TestOutbox_VerdictClearsAPendingCheckpoint(t *testing.T) {
	recv := newSwitchableSink(t)
	h := newHarness(t,
		gb10Node("spark-a"),
		checkpointingSoak("soak", 60),
		webhookSink("results", recv.URL),
		profile("acceptance", []string{"results"}, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	o := &DeliveryOutbox{Policy: sink.TransportPolicy{AllowPlainHTTP: true}} // never started
	o.Client = h.c
	h.r.Outbox = o

	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")
	h.logs[pod.Name] = "tflops=51.2\nmax_rel_error=0.001\n"
	h.nowVal = h.nowVal.Add(90 * time.Second)
	h.reconcile("run1")
	if _, pending := h.run("run1").Annotations[pendingCheckpointAnnotation()]; !pending {
		t.Fatal("no pending checkpoint marker to clear; this test would prove nothing")
	}
	ck := outboxKey(h.run("run1"), "results", contract.ReasonCheckpoint, "")
	if _, queued := o.jobs[ck]; !queued {
		t.Fatal("the checkpoint is not queued")
	}

	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	for i := 0; i < 10 && !isTerminal(h.run("run1").Status.Phase); i++ {
		h.reconcile("run1")
	}
	if !isTerminal(h.run("run1").Status.Phase) {
		t.Fatalf("phase = %q, want terminal", h.run("run1").Status.Phase)
	}
	if v, pending := h.run("run1").Annotations[pendingCheckpointAnnotation()]; pending {
		t.Errorf("a terminal run still marks checkpoint %q pending", v)
	}
	o.mu.Lock()
	_, queued := o.jobs[ck]
	o.mu.Unlock()
	if queued {
		t.Error("a terminal run's checkpoint is still queued behind its verdict")
	}
}

// A dead sink costs one attempt per cooldown, not one per queued delivery:
// consecutive transient failures open its breaker, an open breaker sends
// nothing, the cooldown lets exactly one probe through, a failed probe opens
// it again and a successful one closes it. Every transition is on the sink's
// status, in an Event on the sink, and in the circuit-state metric.
func TestOutbox_CircuitBreakerOpensProbesAndCloses(t *testing.T) {
	recv := newSwitchableSink(t)
	h := newHarness(t, webhookSink("flaky", recv.URL))
	events := record.NewFakeRecorder(100)
	m := NewOutboxMetrics()
	reg := prometheus.NewRegistry()
	if err := m.Register(reg); err != nil {
		t.Fatal(err)
	}
	const cooldown = 400 * time.Millisecond
	o := h.startOutbox(&DeliveryOutbox{
		Policy:           sink.TransportPolicy{AllowPlainHTTP: true},
		Recorder:         events,
		Metrics:          m,
		BreakerThreshold: 2,
		BreakerCooldown:  cooldown,
		BaseBackoff:      time.Millisecond, MaxBackoff: 2 * time.Millisecond,
		MaxAttempts: 100,
	})
	run := newRun("run1", "acceptance", "spark-a")
	nn := types.NamespacedName{Namespace: "burnin", Name: "run1"}
	env := sink.EnvelopeFor(run, "acceptance", contract.ReasonPhaseChanged, "Passed", time.Now(), nil, false, nil)
	key := outboxKey(run, "flaky", contract.ReasonPhaseChanged, "Passed")
	sinkLabels := map[string]string{"namespace": "burnin", "sink": "flaky"}

	o.Submit(key, nn, "flaky", env, true, time.Time{})
	waitFor(t, "the breaker to open", func() bool {
		c := h.sinkCondition("flaky")
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == "Open"
	})
	if n := recv.hits.Load(); n != 2 {
		t.Errorf("attempts before the breaker opened = %d, want the threshold, 2", n)
	}
	if v := metricValue(t, reg, "burnin_operator_sink_circuit_state", sinkLabels); v != breakerOpen {
		t.Errorf("circuit state metric = %v, want %d (open)", v, breakerOpen)
	}

	// While open, nothing is sent — not the waiting delivery, not a new one.
	other := outboxKey(run, "flaky", contract.ReasonTestCompleted, "a/n1")
	o.Submit(other, nn, "flaky", env, false, time.Time{})
	time.Sleep(cooldown / 2)
	if n := recv.hits.Load(); n != 2 {
		t.Errorf("an open breaker let %d attempts through, want none", n-2)
	}
	if v := metricValue(t, reg, "burnin_operator_sink_outbox_depth", nil); v != 2 {
		t.Errorf("outbox depth = %v, want 2 deliveries waiting on the breaker", v)
	}

	// The cooldown passes: one probe, which fails, and the breaker re-opens.
	waitFor(t, "the half-open probe", func() bool { return recv.hits.Load() >= 3 })
	time.Sleep(cooldown / 4)
	if n := recv.hits.Load(); n != 3 {
		t.Errorf("half-open let %d attempts through, want exactly one probe", n-2)
	}

	// The sink recovers: the next probe lands and the breaker closes, and the
	// deliveries it held drain.
	recv.healthy.Store(true)
	waitFor(t, "the held delivery to land", func() bool {
		return o.Submit(key, nn, "flaky", env, true, time.Time{}) == deliveryDelivered
	})
	waitFor(t, "the breaker to close", func() bool {
		c := h.sinkCondition("flaky")
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "Closed"
	})
	waitFor(t, "the outbox to drain", func() bool {
		return metricValue(t, reg, "burnin_operator_sink_outbox_depth", nil) == 0
	})
	if v := metricValue(t, reg, "burnin_operator_sink_circuit_state", sinkLabels); v != breakerClosed {
		t.Errorf("circuit state metric = %v, want %d (closed)", v, breakerClosed)
	}
	if v := metricValue(t, reg, "burnin_operator_sink_outbox_attempts_total",
		map[string]string{"sink": "flaky", "result": "transient"}); v != 3 {
		t.Errorf("transient attempts = %v, want 3 (two to open, one failed probe)", v)
	}
	if v := metricValue(t, reg, "burnin_operator_sink_outbox_attempts_total",
		map[string]string{"sink": "flaky", "result": "success"}); v < 1 {
		t.Errorf("successful attempts = %v, want at least the probe", v)
	}

	var reasons []string
	for _, e := range drainEvents(events) {
		reasons = append(reasons, strings.Fields(e)[1])
	}
	want := []string{"CircuitOpen", "CircuitHalfOpen", "CircuitOpen", "CircuitHalfOpen", "CircuitClosed"}
	if strings.Join(reasons, ",") != strings.Join(want, ",") {
		t.Errorf("sink Events = %v, want %v", reasons, want)
	}
}

// A delivery still failing transiently once MaxAge has passed since it became
// owed is given up for good — both when an attempt fails and when it is
// waiting behind an open breaker — and Submitting the same envelope again
// does not restart it. It is counted, not dropped silently.
func TestOutbox_MaxAgeGivesUp(t *testing.T) {
	recv := newSwitchableSink(t)
	h := newHarness(t, webhookSink("dead", recv.URL), webhookSink("dead2", recv.URL))
	m := NewOutboxMetrics()
	reg := prometheus.NewRegistry()
	if err := m.Register(reg); err != nil {
		t.Fatal(err)
	}
	o := h.startOutbox(&DeliveryOutbox{
		Policy:           sink.TransportPolicy{AllowPlainHTTP: true},
		Metrics:          m,
		MaxAge:           time.Hour,
		BreakerThreshold: -1,
		BaseBackoff:      time.Millisecond, MaxBackoff: 2 * time.Millisecond,
	})
	run := newRun("run1", "acceptance", "spark-a")
	nn := types.NamespacedName{Namespace: "burnin", Name: "run1"}
	env := sink.EnvelopeFor(run, "acceptance", contract.ReasonPhaseChanged, "Passed", time.Now(), nil, false, nil)

	key := outboxKey(run, "dead", contract.ReasonPhaseChanged, "Passed")
	o.Submit(key, nn, "dead", env, true, time.Now().Add(-2*time.Hour))
	waitFor(t, "the delivery to be given up", func() bool {
		return o.Submit(key, nn, "dead", env, true, time.Time{}) == deliveryExpired
	})
	if n := recv.hits.Load(); n != 1 {
		t.Errorf("an over-age delivery was attempted %d times, want one final attempt", n)
	}
	if v := metricValue(t, reg, "burnin_operator_sink_outbox_failures_total",
		map[string]string{"sink": "dead", "reason": "expired"}); v != 1 {
		t.Errorf("expired failures = %v, want 1", v)
	}

	// Behind an open breaker the delivery is never attempted again, and it
	// must still not wait out the cooldown past its MaxAge.
	o2 := h.startOutbox(&DeliveryOutbox{
		Policy:           sink.TransportPolicy{AllowPlainHTTP: true},
		MaxAge:           300 * time.Millisecond,
		BreakerThreshold: 1,
		BreakerCooldown:  time.Hour,
		BaseBackoff:      time.Millisecond, MaxBackoff: 2 * time.Millisecond,
	})
	key2 := outboxKey(run, "dead2", contract.ReasonPhaseChanged, "Passed")
	before := recv.hits.Load()
	o2.Submit(key2, nn, "dead2", env, true, time.Time{})
	waitFor(t, "the delivery held by the breaker to be given up at MaxAge", func() bool {
		return o2.Submit(key2, nn, "dead2", env, true, time.Time{}) == deliveryExpired
	})
	if n := recv.hits.Load() - before; n != 1 {
		t.Errorf("attempts behind an hour-long breaker = %d, want the one that opened it", n)
	}
}

// End to end through the run: a terminal delivery to a sink that never comes
// back is given up once MaxAge has passed since the run finished. The run
// records why (a condition and an Event), stops owing the delivery so its TTL
// can proceed, and its verdict is untouched.
func TestOutbox_TerminalDeliveryGivenUpAfterMaxAge(t *testing.T) {
	recv := newSwitchableSink(t)
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		webhookSink("dead", recv.URL),
		profile("acceptance", []string{"dead"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	events := record.NewFakeRecorder(100)
	h.r.Recorder = events
	// The outbox's clock stands two hours after the run's: MaxAge is past by
	// the time the terminal delivery is first tried.
	later := h.nowVal.Add(2 * time.Hour)
	h.startOutbox(&DeliveryOutbox{
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		Now:         func() time.Time { return later },
		MaxAge:      time.Hour,
		BaseBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond,
	})

	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	waitFor(t, "the terminal delivery to be given up", func() bool {
		h.reconcile("run1")
		_, pending := h.run("run1").Annotations[pendingDeliveryAnnotation()]
		return isTerminal(h.run("run1").Status.Phase) && !pending
	})
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("phase = %q; giving up a delivery must not touch the verdict", run.Status.Phase)
	}
	c := meta.FindStatusCondition(run.Status.Conditions, conditionDeliveryFailed)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != "DeliveryMaxAgeExceeded" {
		t.Fatalf("TerminalDeliveryFailed condition = %+v, want True/DeliveryMaxAgeExceeded", c)
	}
	var found bool
	for _, e := range drainEvents(events) {
		found = found || strings.Contains(e, "TerminalDeliveryFailed")
	}
	if !found {
		t.Error("no TerminalDeliveryFailed Event on the run")
	}
	if recv.hits.Load() == 0 {
		t.Error("the sink was never tried; the give-up must follow a real attempt")
	}
}

// The collectors register on controller-runtime's registry — the one the
// manager serves on /metrics — and registering twice is harmless.
func TestOutboxMetrics_ExposedOnTheManagerRegistry(t *testing.T) {
	m := NewOutboxMetrics()
	for i := 0; i < 2; i++ {
		if err := m.Register(ctrlmetrics.Registry); err != nil {
			t.Fatalf("Register #%d: %v", i+1, err)
		}
	}
	m.setDepth(3)
	m.attempt("burnin", "s", "success")
	m.failure("burnin", "s", "expired")
	m.breakerState("burnin", "s", breakerHalfOpen)
	for name, want := range map[string]float64{
		"burnin_operator_sink_outbox_depth":          3,
		"burnin_operator_sink_outbox_attempts_total": 1,
		"burnin_operator_sink_outbox_failures_total": 1,
		"burnin_operator_sink_circuit_state":         breakerHalfOpen,
	} {
		if got := metricValue(t, ctrlmetrics.Registry, name, nil); got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	var nilMetrics *OutboxMetrics
	nilMetrics.setDepth(1) // an outbox without metrics must not panic
}
