package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func ownsPending(run *burninv1alpha1.BurnInRun, reason contract.Reason, key string) bool {
	return pendingDeliveryIndex(run, reason, key) >= 0
}

// Issue #635: the Running phase change and a TestCompleted used to live only
// in the in-memory outbox, so a manager restart while the sink was down lost
// them for good. They are now owed in status, in the same write as the result
// they announce, and the next manager re-sends them under the same
// deliveryId — without moving the run.
func TestOutbox_RunningAndTestCompletedSurviveAManagerRestart(t *testing.T) {
	recv := newSwitchableSink(t)
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("fp4"),
		webhookSink("results", recv.URL),
		profile("acceptance", []string{"results"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a", "spark-b"),
	)
	const forever = 100 * 365 * 24 * time.Hour // the harness clock is in the past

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
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	const done = "fp4/spark-a"
	for i := 0; i < 5 && !ownsPending(h.run("run1"), contract.ReasonTestCompleted, done); i++ {
		h.reconcile("run1")
	}
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %q, want Running (spark-b is still owed a result)", run.Status.Phase)
	}
	if !ownsPending(run, contract.ReasonPhaseChanged, "Running") || !ownsPending(run, contract.ReasonTestCompleted, done) {
		t.Fatalf("status.pendingDeliveries = %+v, want Running and %s owed while the sink is down",
			run.Status.PendingDeliveries, done)
	}
	if c := meta.FindStatusCondition(run.Status.Conditions, conditionDeliveryPending); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("%s = %+v, want True while deliveries are owed", conditionDeliveryPending, c)
	}
	waitFor(t, "the first manager to try the sink", func() bool { return recv.hits.Load() > 0 })

	// The manager goes away; the sink recovers while nobody is running.
	stop()
	<-stopped
	recv.healthy.Store(true)

	h.r = h.newReconciler()
	h.startOutbox(&DeliveryOutbox{Policy: sink.TransportPolicy{AllowPlainHTTP: true}, MaxAge: forever})
	waitFor(t, "the owed envelopes to be re-sent and struck off", func() bool {
		h.reconcile("run1")
		return len(h.run("run1").Status.PendingDeliveries) == 0
	})

	run = h.run("run1")
	want := map[string]bool{
		contract.NewDeliveryID(string(run.UID), contract.ReasonPhaseChanged, "Running"): false,
		contract.NewDeliveryID(string(run.UID), contract.ReasonTestCompleted, done):     false,
	}
	recv.mu.Lock()
	for _, e := range recv.got {
		if _, ok := want[e.DeliveryID]; ok {
			want[e.DeliveryID] = true
		}
	}
	recv.mu.Unlock()
	for id, got := range want {
		if !got {
			t.Errorf("deliveryId %s was never accepted by the sink after the restart", id)
		}
	}
	if run.Status.Phase != burninv1alpha1.RunRunning {
		t.Errorf("phase = %q; replaying a delivery must not move the run", run.Status.Phase)
	}
	if c := meta.FindStatusCondition(run.Status.Conditions, conditionDeliveryPending); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("%s = %+v, want False once everything settled", conditionDeliveryPending, c)
	}
}

// The verdict supersedes what is owed: the terminal envelope carries every
// result, so a terminal run owes nothing in status.pendingDeliveries and the
// verdict is the one a dead sink would have had anyway.
func TestPendingDeliveries_VerdictClearsThem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		webhookSink("dead", srv.URL),
		profile("acceptance", []string{"dead"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.r.Outbox = &DeliveryOutbox{Client: h.c, Policy: sink.TransportPolicy{AllowPlainHTTP: true}} // never started

	h.reconcile("run1")
	h.reconcile("run1")
	if !ownsPending(h.run("run1"), contract.ReasonPhaseChanged, "Running") {
		t.Fatal("the Running envelope is not owed; this test would prove nothing")
	}
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	for i := 0; i < 10 && !isTerminal(h.run("run1").Status.Phase); i++ {
		h.reconcile("run1")
	}
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed with every sink down", run.Status.Phase)
	}
	if len(run.Status.PendingDeliveries) != 0 {
		t.Errorf("a terminal run still owes %+v", run.Status.PendingDeliveries)
	}
	if c := meta.FindStatusCondition(run.Status.Conditions, conditionDeliveryPending); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("%s = %+v, want False after the verdict", conditionDeliveryPending, c)
	}
}

// A sink that refuses for good settles the debt as a failure: struck off,
// said out loud as an Event, never retried, and never a verdict change.
func TestPendingDeliveries_PermanentFailureIsStruckOffLoudly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		webhookSink("refuses", srv.URL),
		profile("acceptance", []string{"refuses"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	events := record.NewFakeRecorder(100)
	h.r.Recorder = events
	h.startOutbox(&DeliveryOutbox{Policy: sink.TransportPolicy{AllowPlainHTTP: true}, Wake: func(types.NamespacedName) {}})

	h.reconcile("run1")
	h.reconcile("run1")
	waitFor(t, "the refused Running envelope to be struck off", func() bool {
		h.reconcile("run1")
		return !ownsPending(h.run("run1"), contract.ReasonPhaseChanged, "Running")
	})
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunRunning {
		t.Errorf("phase = %q; a refused delivery must not move the run", got)
	}
	found := false
	for _, e := range drainEvents(events) {
		found = found || strings.Contains(e, "DeliveryFailed")
	}
	if !found {
		t.Error("a permanently refused delivery was struck off silently: no DeliveryFailed Event")
	}
}

// The list is bounded: past maxPendingDeliveries the oldest TestCompleted
// stops being owed durably, the Running change is kept, and that is said.
func TestPendingDeliveries_AreBounded(t *testing.T) {
	h := newHarness(t)
	events := record.NewFakeRecorder(10)
	h.r.Recorder = events
	run := newRun("run1", "acceptance", "spark-a")
	now := time.Now()
	h.r.owe(context.Background(), run, contract.ReasonPhaseChanged, "Running", now, 1)
	for i := 0; i < maxPendingDeliveries+5; i++ {
		h.r.owe(context.Background(), run, contract.ReasonTestCompleted, "t/"+strings.Repeat("n", i+1), now, int64(i+2))
	}
	if n := len(run.Status.PendingDeliveries); n != maxPendingDeliveries {
		t.Errorf("len(pendingDeliveries) = %d, want the bound %d", n, maxPendingDeliveries)
	}
	if !ownsPending(run, contract.ReasonPhaseChanged, "Running") {
		t.Error("the Running change was evicted ahead of a TestCompleted")
	}
	if ownsPending(run, contract.ReasonTestCompleted, "t/n") {
		t.Error("the oldest TestCompleted was not the one evicted")
	}
	if len(drainEvents(events)) == 0 {
		t.Error("eviction was silent")
	}
}
