package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// attemptSink is a webhook receiver that records EVERY attempt, accepted or
// not, so a test can see what a retry carried. It answers 503 until healthy.
type attemptSink struct {
	*httptest.Server
	healthy  atomic.Bool
	mu       sync.Mutex
	attempts []contract.Envelope
	accepted []contract.Envelope
}

func newAttemptSink(t *testing.T) *attemptSink {
	s := &attemptSink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env contract.Envelope
		_ = json.NewDecoder(r.Body).Decode(&env)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.attempts = append(s.attempts, env)
		if !s.healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		s.accepted = append(s.accepted, env)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *attemptSink) snapshot() (attempts, accepted []contract.Envelope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]contract.Envelope(nil), s.attempts...), append([]contract.Envelope(nil), s.accepted...)
}

// sequenceByDelivery maps each deliveryId to the one sequence every attempt
// of it carried, and fails if any two attempts of one delivery disagree, if
// any envelope has none, or if two deliveries share one.
func sequenceByDelivery(t *testing.T, envs []contract.Envelope) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, e := range envs {
		if e.Sequence <= 0 {
			t.Errorf("%s %s (%s) carries no sequence", e.Reason, e.Phase, e.DeliveryID)
			continue
		}
		if prev, ok := out[e.DeliveryID]; ok && prev != e.Sequence {
			t.Errorf("deliveryId %s (%s) was sent with sequence %d and again with %d; a retry must carry the same one",
				e.DeliveryID, e.Reason, prev, e.Sequence)
		}
		out[e.DeliveryID] = e.Sequence
	}
	owner := map[int64]string{}
	for id, seq := range out {
		if other, ok := owner[seq]; ok {
			t.Errorf("deliveries %s and %s share sequence %d", other, id, seq)
		}
		owner[seq] = id
	}
	return out
}

// Issue #1161: the sequence is assigned when the delivery becomes owed and is
// stored with the record of it, so every retry before a manager restart and
// every replay after it carries the same value, and the run's envelopes are
// strictly ordered by it — Running, each TestCompleted, and the verdict last.
func TestDeliverySequence_SurvivesRetryAndRestart(t *testing.T) {
	recv := newAttemptSink(t)
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("fp4"),
		webhookSink("results", recv.URL),
		profile("acceptance", []string{"results"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a", "spark-b"),
	)
	const forever = 100 * 365 * 24 * time.Hour // the harness clock is in the past

	// A first manager whose sink is down: two attempts each, a millisecond
	// apart, then the round is spent and only a pass re-submits it.
	first := &DeliveryOutbox{
		Client:      h.c,
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond,
		MaxAttempts: 2,
		MaxAge:      forever,
		// This test counts rounds of attempts; the default breaker opens on
		// the fifth consecutive failure and parks the rest for a minute,
		// which is not what it is about.
		BreakerThreshold: -1,
	}
	h.r.Outbox = first
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = first.Start(ctx); close(stopped) }()

	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	const doneA, doneB = "fp4/spark-a", "fp4/spark-b"
	for i := 0; i < 5 && !ownsPending(h.run("run1"), contract.ReasonTestCompleted, doneA); i++ {
		h.reconcile("run1")
	}
	run := h.run("run1")
	owed := map[string]int64{}
	for _, pd := range run.Status.PendingDeliveries {
		owed[pd.Key] = pd.Sequence
	}
	if owed["Running"] != 1 || owed[doneA] != 2 || run.Status.DeliverySequence != 2 {
		t.Fatalf("pendingDeliveries = %+v, deliverySequence = %d; want Running owed as 1, %s as 2, counter at 2",
			run.Status.PendingDeliveries, run.Status.DeliverySequence, doneA)
	}
	// A spent round is re-submitted by a later pass: a retry of a retry.
	waitFor(t, "both owed envelopes to be retried", func() bool {
		attempts, _ := recv.snapshot()
		return len(attempts) >= 4
	})
	// Both rounds must be SPENT before the pass: a pass that lands while an
	// entry is still pending only re-points it, and nothing re-submits it
	// afterwards. Wait for the outbox to say so; the attempt count is reached
	// a moment before the entry settles. A spent entry is either kept as
	// retryable (tracked) or already forgotten (untracked), so "spent" is
	// "no longer pending".
	waitFor(t, "both owed envelopes to be spent", func() bool {
		for _, pd := range run.Status.PendingDeliveries {
			key := outboxKey(run, "results", contract.Reason(pd.Reason), pd.Key)
			if st, ok := first.Peek(key); ok && st == deliveryPending {
				return false
			}
		}
		return true
	})
	h.reconcile("run1")
	waitFor(t, "a later pass to re-submit the spent round", func() bool {
		attempts, _ := recv.snapshot()
		return len(attempts) >= 6
	})

	// The manager goes away with both still owed; the sink recovers.
	stop()
	<-stopped
	recv.healthy.Store(true)

	h.r = h.newReconciler()
	h.startOutbox(&DeliveryOutbox{Policy: sink.TransportPolicy{AllowPlainHTTP: true}, MaxAge: forever, Workers: 4})
	waitFor(t, "the owed envelopes to be replayed and struck off", func() bool {
		h.reconcile("run1")
		return len(h.run("run1").Status.PendingDeliveries) == 0
	})

	// The rest of the run, on the new manager.
	h.finishPod(h.pods("run1")["spark-b"], 0, fp4Stdout, "Completed")
	for i := 0; i < 10 && !isTerminal(h.run("run1").Status.Phase); i++ {
		h.reconcile("run1")
	}
	run = h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed", run.Status.Phase)
	}
	waitFor(t, "the terminal envelope to land", func() bool {
		h.reconcile("run1")
		_, pending := h.run("run1").Annotations[pendingDeliveryAnnotation()]
		return !pending
	})

	attempts, accepted := recv.snapshot()
	seqs := sequenceByDelivery(t, attempts)
	uid := string(run.UID)
	id := func(r contract.Reason, key string) string { return contract.NewDeliveryID(uid, r, key) }
	want := []struct {
		name string
		id   string
		seq  int64
	}{
		{"Running", id(contract.ReasonPhaseChanged, "Running"), 1},
		{doneA, id(contract.ReasonTestCompleted, doneA), 2},
		{doneB, id(contract.ReasonTestCompleted, doneB), 3},
		{"Passed", id(contract.ReasonPhaseChanged, "Passed"), 4},
	}
	for _, w := range want {
		if got := seqs[w.id]; got != w.seq {
			t.Errorf("%s carried sequence %d, want %d", w.name, got, w.seq)
		}
	}
	if got := h.run("run1").Status.DeliverySequence; got != 4 {
		t.Errorf("status.deliverySequence = %d, want 4: the verdict's is the last assigned", got)
	}
	landed := map[string]bool{}
	for _, e := range accepted {
		landed[e.DeliveryID] = true
	}
	for _, w := range want {
		if !landed[w.id] {
			t.Errorf("%s was never accepted", w.name)
		}
	}
}

// Issue #1161 itself: with several workers, the outbox lands a run's
// envelopes in whatever order its workers finish. Here the Running envelope
// is held at the sink until the verdict has landed, the order that made a
// receiver keeping "the latest phase" go back from Passed to Running. The
// sequences still say the true order, so a receiver ordering by them ends on
// the verdict.
func TestDeliverySequence_OrdersWhatParallelWorkersDeliverOutOfOrder(t *testing.T) {
	releaseRunning := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(releaseRunning) }) }
	t.Cleanup(release)
	var mu sync.Mutex
	var arrived []contract.Envelope
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env contract.Envelope
		_ = json.NewDecoder(r.Body).Decode(&env)
		if env.Reason == contract.ReasonPhaseChanged && env.Phase == string(burninv1alpha1.RunRunning) {
			<-releaseRunning
		}
		mu.Lock()
		arrived = append(arrived, env)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		webhookSink("results", srv.URL),
		profile("acceptance", []string{"results"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.startOutbox(&DeliveryOutbox{
		Policy:         sink.TransportPolicy{AllowPlainHTTP: true},
		Workers:        4,
		AttemptTimeout: time.Minute,
		Wake:           func(types.NamespacedName) {},
	})

	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed")
	for i := 0; i < 10 && !isTerminal(h.run("run1").Status.Phase); i++ {
		h.reconcile("run1")
	}
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed", got)
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(arrived) }
	waitFor(t, "TestCompleted and Passed to land ahead of the held Running", func() bool { return count() >= 2 })
	release()
	waitFor(t, "the held Running envelope to land", func() bool { return count() >= 3 })

	mu.Lock()
	got := append([]contract.Envelope(nil), arrived...)
	mu.Unlock()
	if last := got[len(got)-1]; last.Phase != string(burninv1alpha1.RunRunning) {
		t.Fatalf("the Running envelope arrived before the verdict (%s last); this test would prove nothing", last.Phase)
	}
	seqs := sequenceByDelivery(t, got)

	// A receiver that keeps the envelope with the highest sequence.
	var latest contract.Envelope
	for _, e := range got {
		if e.Sequence > latest.Sequence {
			latest = e
		}
	}
	if latest.Phase != string(burninv1alpha1.RunPassed) || latest.Reason != contract.ReasonPhaseChanged {
		t.Errorf("ordering by sequence ends on %s %s, want the Passed phase change", latest.Reason, latest.Phase)
	}
	sort.Slice(got, func(i, j int) bool { return got[i].Sequence < got[j].Sequence })
	var order []string
	for _, e := range got {
		order = append(order, string(e.Reason)+"/"+e.Phase)
	}
	wantOrder := []string{"RunPhaseChanged/Running", "TestCompleted/Running", "RunPhaseChanged/Passed"}
	if len(order) != len(wantOrder) {
		t.Fatalf("delivered %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Errorf("in sequence order the envelopes are %v, want %v", order, wantOrder)
			break
		}
	}
	if len(seqs) != 3 {
		t.Errorf("%d distinct deliveries, want 3", len(seqs))
	}
}

// A checkpoint's sequence is kept in status.checkpointDelivery, so the replay
// after a restart carries the one the first manager assigned, and it sits
// between the Running change before it and the verdict after it.
func TestDeliverySequence_CheckpointKeepsItsSequenceAcrossARestart(t *testing.T) {
	recv := newAttemptSink(t)
	h := newHarness(t,
		gb10Node("spark-a"),
		checkpointingSoak("soak", 60),
		webhookSink("results", recv.URL),
		profile("acceptance", []string{"results"}, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	const forever = 100 * 365 * 24 * time.Hour

	first := &DeliveryOutbox{
		Client:      h.c,
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		BaseBackoff: time.Hour, MaxBackoff: time.Hour,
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

	run := h.run("run1")
	cd := run.Status.CheckpointDelivery
	if cd == nil || cd.Checkpoint != 1 || cd.Sequence != 2 {
		t.Fatalf("status.checkpointDelivery = %+v, want checkpoint 1 as sequence 2 (Running is 1)", cd)
	}
	waitFor(t, "the first manager to try the checkpoint", func() bool {
		attempts, _ := recv.snapshot()
		for _, e := range attempts {
			if e.Reason == contract.ReasonCheckpoint {
				return true
			}
		}
		return false
	})
	stop()
	<-stopped
	recv.healthy.Store(true)

	h.r = h.newReconciler()
	h.startOutbox(&DeliveryOutbox{Policy: sink.TransportPolicy{AllowPlainHTTP: true}, MaxAge: forever, Workers: 4})
	waitFor(t, "the replayed checkpoint to land", func() bool {
		h.reconcile("run1")
		_, accepted := recv.snapshot()
		for _, e := range accepted {
			if e.Reason == contract.ReasonCheckpoint {
				return true
			}
		}
		return false
	})
	attempts, _ := recv.snapshot()
	seqs := sequenceByDelivery(t, attempts)
	cpID := contract.NewDeliveryID(string(run.UID), contract.ReasonCheckpoint, "1")
	if got := seqs[cpID]; got != 2 {
		t.Errorf("checkpoint 1 carried sequence %d across the restart, want 2", got)
	}
	if got := h.run("run1").Status.DeliverySequence; got != 2 {
		t.Errorf("status.deliverySequence = %d after the replay, want 2: a replay assigns nothing new", got)
	}
}

// The in-memory high-water mark: a status write that never landed must not
// let the next pass hand the same sequence to a different delivery.
func TestDeliverySequence_ALostStatusWriteDoesNotReuseASequence(t *testing.T) {
	h := newHarness(t)
	run := newRun("run1", "acceptance", "spark-a")
	run.UID = "uid-1"
	if got := h.r.nextDeliverySequence(run); got != 1 {
		t.Fatalf("first sequence = %d, want 1", got)
	}
	// The write carrying 1 was lost: the next pass reads the run as it was.
	stale := run.DeepCopy()
	stale.Status.DeliverySequence = 0
	if got := h.r.nextDeliverySequence(stale); got != 2 {
		t.Errorf("after a lost write the next sequence = %d, want 2", got)
	}
	// A new manager knows only what status says.
	h.r = h.newReconciler()
	if got := h.r.nextDeliverySequence(stale); got != 3 {
		t.Errorf("a new manager assigned %d from deliverySequence %d, want 3", got, 2)
	}
	h.r.forgetDeliverySequence(run.UID)
}
