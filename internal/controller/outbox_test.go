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

	"github.com/go-logr/logr/funcr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func webhookSink(name, url string) *burninv1alpha1.BurnInSink {
	return &burninv1alpha1.BurnInSink{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInSinkSpec{
			Type:    burninv1alpha1.SinkWebhook,
			Webhook: &burninv1alpha1.WebhookSink{URL: url},
		},
	}
}

// startOutbox wires an outbox into the harness's reconciler and runs its
// workers for the life of the test.
func (h *harness) startOutbox(o *DeliveryOutbox) *DeliveryOutbox {
	h.t.Helper()
	if o.Client == nil {
		o.Client = h.c
	}
	h.r.Outbox = o
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = o.Start(ctx); close(done) }()
	h.t.Cleanup(func() { cancel(); <-done })
	return o
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// THE POINT OF THE OUTBOX. A sink that does not answer must not hold up the
// run's reconcile — and through it, with one worker, every other run's. Before
// the outbox each delivering pass waited up to deliveryTimeout (15 s) on this
// server; now every pass returns at once, the run reaches its verdict, and the
// terminal envelope lands when the sink comes back.
func TestOutbox_ASlowSinkDoesNotStallReconcile(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var got []contract.Reason
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		var env contract.Envelope
		_ = json.NewDecoder(r.Body).Decode(&env)
		mu.Lock()
		got = append(got, env.Reason)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		webhookSink("slow", srv.URL),
		profile("acceptance", []string{"slow"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	woken := make(chan types.NamespacedName, 8)
	h.startOutbox(&DeliveryOutbox{
		Policy:         sink.TransportPolicy{AllowPlainHTTP: true},
		AttemptTimeout: time.Minute, // longer than the test: only the outbox may wait on it
		Wake:           func(nn types.NamespacedName) { woken <- nn },
	})

	timed := func() {
		t.Helper()
		start := time.Now()
		h.reconcile("run1")
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("a reconcile took %v while the sink was unresponsive", d)
		}
	}
	timed()
	timed()
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	for i := 0; i < 25 && h.run("run1").Status.Phase != burninv1alpha1.RunPassed; i++ {
		timed()
	}
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed while the sink hangs", got)
	}
	if _, pending := h.run("run1").Annotations[pendingDeliveryAnnotation()]; !pending {
		t.Fatal("the terminal delivery is not marked pending while the sink hangs")
	}
	h.assertNoStrandedCordons()

	// The sink comes back: the outbox delivers, wakes the run for each
	// tracked delivery that settles (Running and TestCompleted are tracked
	// too, issue #635), and a pass after the terminal one clears the marker.
	close(release)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case nn := <-woken:
			if nn.Name != "run1" {
				t.Errorf("woke %v, want run1", nn)
			}
		case <-deadline:
			t.Fatal("the outbox never woke the run after its terminal delivery landed")
		}
		h.reconcile("run1")
		if _, pending := h.run("run1").Annotations[pendingDeliveryAnnotation()]; !pending {
			break
		}
	}
	// The terminal delivery clearing its marker does not mean the Running
	// delivery has landed: the outbox runs several workers, so the two can
	// settle in either order. Wait for both, with a ceiling far above any
	// scheduling delay, instead of sampling once.
	countPhases := func() (int, []contract.Reason) {
		mu.Lock()
		defer mu.Unlock()
		var n int
		for _, r := range got {
			if r == contract.ReasonPhaseChanged {
				n++
			}
		}
		return n, append([]contract.Reason(nil), got...)
	}
	var phases int
	var seen []contract.Reason
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if phases, seen = countPhases(); phases >= 2 {
			break
		}
	}
	if phases != 2 {
		t.Errorf("phase deliveries = %d (%v), want Running and Passed", phases, seen)
	}
}

// Transient failures are retried with backoff inside the outbox, and the
// success is recorded on the sink's status.
func TestOutbox_RetriesATransientFailure(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := newHarness(t, webhookSink("flaky", srv.URL))
	o := h.startOutbox(&DeliveryOutbox{
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		BaseBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond,
	})
	run := newRun("run1", "acceptance", "spark-a")
	env := sink.EnvelopeFor(run, "acceptance", contract.ReasonPhaseChanged, "Passed", time.Now(), nil, false, nil)
	key := outboxKey(run, "flaky", contract.ReasonPhaseChanged, "Passed")
	nn := types.NamespacedName{Namespace: "burnin", Name: "run1"}

	if st := o.Submit(key, nn, "flaky", env, true, time.Time{}); st != deliveryPending {
		t.Fatalf("first Submit = %v, want pending", st)
	}
	waitFor(t, "the retried delivery to land", func() bool {
		return o.Submit(key, nn, "flaky", env, true, time.Time{}) == deliveryDelivered
	})
	if n := hits.Load(); n != 3 {
		t.Errorf("attempts = %d, want 3 (two 503s, then success)", n)
	}
	var s burninv1alpha1.BurnInSink
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "flaky"}, &s); err != nil {
		t.Fatal(err)
	}
	if s.Status.LastDelivery == nil || s.Status.LastError != "" {
		t.Errorf("sink status after recovery = %+v, want a delivery and no error", s.Status)
	}
}

// A permanent failure is tried once and reported, not retried; a transient
// one that outlives MaxAttempts is reported as retryable and a later Submit
// starts it over — that is how reconcileTerminal keeps the verdict alive.
func TestOutbox_PermanentAndExhaustedFailures(t *testing.T) {
	var rejected, down atomic.Int32
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rejected.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer reject.Close()
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		down.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer unavailable.Close()

	h := newHarness(t, webhookSink("reject", reject.URL), webhookSink("down", unavailable.URL))
	o := h.startOutbox(&DeliveryOutbox{
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		MaxAttempts: 3, BaseBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond,
	})
	run := newRun("run1", "acceptance", "spark-a")
	env := sink.EnvelopeFor(run, "acceptance", contract.ReasonPhaseChanged, "Failed", time.Now(), nil, false, nil)
	nn := types.NamespacedName{Namespace: "burnin", Name: "run1"}

	kr := outboxKey(run, "reject", contract.ReasonPhaseChanged, "Failed")
	o.Submit(kr, nn, "reject", env, true, time.Time{})
	waitFor(t, "the rejection to settle", func() bool { return o.Submit(kr, nn, "reject", env, true, time.Time{}) == deliveryFailedPermanent })
	if n := rejected.Load(); n != 1 {
		t.Errorf("a 400 was attempted %d times, want once", n)
	}

	kd := outboxKey(run, "down", contract.ReasonPhaseChanged, "Failed")
	o.Submit(kd, nn, "down", env, true, time.Time{})
	waitFor(t, "MaxAttempts to run out", func() bool { return down.Load() == 3 })
	// The next Submit sees the retryable failure and starts a fresh round.
	waitFor(t, "a fresh round", func() bool { o.Submit(kd, nn, "down", env, true, time.Time{}); return down.Load() > 3 })
}

// A newer checkpoint replaces an older one still waiting, rather than queueing
// a stale snapshot behind it; and the outbox refuses work beyond its capacity
// instead of growing without bound.
func TestOutbox_CheckpointsSupersedeAndCapacityBounds(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	if outboxKey(run, "s", contract.ReasonCheckpoint, "1") != outboxKey(run, "s", contract.ReasonCheckpoint, "2") {
		t.Error("two checkpoints of one run to one sink must share a key so the newer supersedes")
	}
	if outboxKey(run, "s", contract.ReasonTestCompleted, "a/n1") == outboxKey(run, "s", contract.ReasonTestCompleted, "a/n2") {
		t.Error("two test completions must not share a key")
	}
	other := run.DeepCopy()
	other.UID = "a-different-run"
	if outboxKey(run, "s", contract.ReasonPhaseChanged, "Passed") == outboxKey(other, "s", contract.ReasonPhaseChanged, "Passed") {
		t.Error("a recreated run must not read its predecessor's outcome")
	}

	o := &DeliveryOutbox{Capacity: 2} // never started: nothing drains
	nn := types.NamespacedName{Namespace: "burnin", Name: "run1"}
	e1 := sink.EnvelopeFor(run, "p", contract.ReasonCheckpoint, "1", time.Now(), nil, false, nil)
	e2 := sink.EnvelopeFor(run, "p", contract.ReasonCheckpoint, "2", time.Now(), nil, false, nil)
	ck := outboxKey(run, "s", contract.ReasonCheckpoint, "")
	o.Submit(ck, nn, "s", e1, false, time.Time{})
	o.Submit(ck, nn, "s", e2, false, time.Time{})
	if o.Len() != 1 {
		t.Fatalf("two checkpoints occupy %d entries, want 1", o.Len())
	}
	if got := o.jobs[ck].env.DeliveryID; got != e2.DeliveryID {
		t.Error("the queued checkpoint is the older one")
	}
	o.Submit("k2", nn, "s", e1, false, time.Time{})
	if st := o.Submit("k3", nn, "s", e1, false, time.Time{}); st != deliveryRefused {
		t.Errorf("Submit past capacity = %v, want refused", st)
	}
}

// #741: a webhook sink whose URL carries credentials, over plain HTTP, is
// refused — and nothing written about the refusal (the sink's status, the
// run's Event, the controller's log) quotes more of the URL than its host.
func TestOutbox_CredentialsNeverReachStatusEventsOrLogs(t *testing.T) {
	const url = "http://user:PASSWORD@127.0.0.1:1/hook/PATHTOKEN?sig=QUERYTOKEN"
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		webhookSink("leaky", url),
		profile("acceptance", []string{"leaky"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	var logs strings.Builder
	var logMu sync.Mutex
	logger := funcr.New(func(prefix, args string) {
		logMu.Lock()
		logs.WriteString(prefix + " " + args + "\n")
		logMu.Unlock()
	}, funcr.Options{Verbosity: 10})
	events := record.NewFakeRecorder(100)
	h.r.Recorder = events
	h.startOutbox(&DeliveryOutbox{Log: logger, Policy: sink.TransportPolicy{AllowPlainHTTP: true}})

	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	waitFor(t, "the terminal delivery to be given up", func() bool {
		h.reconcile("run1")
		_, pending := h.run("run1").Annotations[pendingDeliveryAnnotation()]
		return h.run("run1").Status.Phase == burninv1alpha1.RunPassed && !pending
	})

	var s burninv1alpha1.BurnInSink
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "leaky"}, &s); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Status.LastError, "credential over plain HTTP") {
		t.Errorf("sink status does not explain the refusal: %q", s.Status.LastError)
	}
	close(events.Events)
	var evs []string
	for e := range events.Events {
		evs = append(evs, e)
	}
	if len(evs) == 0 {
		t.Error("the abandoned terminal delivery raised no Event")
	}
	logMu.Lock()
	defer logMu.Unlock()
	if !strings.Contains(logs.String(), "127.0.0.1") {
		t.Errorf("the log does not name the destination at all; this test would prove nothing:\n%s", logs.String())
	}
	for _, secret := range []string{"PASSWORD", "PATHTOKEN", "QUERYTOKEN", "user:"} {
		if strings.Contains(s.Status.LastError, secret) {
			t.Errorf("sink status leaks %s: %q", secret, s.Status.LastError)
		}
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log leaks %s:\n%s", secret, logs.String())
		}
		for _, e := range evs {
			if strings.Contains(e, secret) {
				t.Errorf("an Event leaks %s: %q", secret, e)
			}
		}
		for _, c := range h.run("run1").Status.Conditions {
			if strings.Contains(c.Message, secret) {
				t.Errorf("run condition leaks %s: %q", secret, c.Message)
			}
		}
	}
}
