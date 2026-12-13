package envtest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// pendingTerminal is the annotation a run carries while its terminal envelope
// is owed to a sink.
const pendingTerminal = "burnin.glimmer.ai/pending-terminal-delivery"

func webhookSinkObj(ns, name, url string, mutate func(*burninv1alpha1.WebhookSink)) *burninv1alpha1.BurnInSink {
	wh := &burninv1alpha1.WebhookSink{URL: url}
	if mutate != nil {
		mutate(wh)
	}
	return &burninv1alpha1.BurnInSink{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       burninv1alpha1.BurnInSinkSpec{Type: burninv1alpha1.SinkWebhook, Webhook: wh},
	}
}

func startOutbox(t *testing.T, o *controller.DeliveryOutbox) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = o.Start(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A webhook that does not answer must not hold up a single reconcile — with
// one controller worker, a stalled reconcile stalls every run's pod kills and
// cordon releases. The run reaches its verdict and gives its node back while
// the sink hangs; the terminal envelope lands when the sink recovers.
func TestSinkDelivery_ASlowSinkDoesNotStallReconcile(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "slow-sink")
	newNode(t, node)

	release := make(chan struct{})
	var delivered atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		delivered.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	create(t,
		webhookSinkObj(ns, "slow", srv.URL, nil),
		customTest(ns, "a", nil),
		profile(ns, "acceptance", []string{"slow"}, burninv1alpha1.ProfileTest{TestRef: "a"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	r := d.reconcilerOver(admin)
	r.Outbox = &controller.DeliveryOutbox{
		Client:         admin,
		Policy:         sink.TransportPolicy{AllowPlainHTTP: true},
		AttemptTimeout: 5 * time.Minute, // longer than the test
	}
	startOutbox(t, r.Outbox)

	var slowest time.Duration
	var run *burninv1alpha1.BurnInRun
	for i := 0; i < 40; i++ {
		start := time.Now()
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		if el := time.Since(start); el > slowest {
			slowest = el
		}
		run = getRun(t, ns, "run")
		if isTerminalPhase(run.Status.Phase) && len(run.Finalizers) == 0 {
			break
		}
		d.playKubelet("run")
	}
	if slowest > 3*time.Second {
		t.Errorf("the slowest reconcile took %v while the sink hung; delivery is still on the reconcile path", slowest)
	}
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed while the sink hangs: %s", run.Status.Phase, summarise(run))
	}
	if n := getNode(t, node); n.Spec.Unschedulable {
		t.Error("the node is still cordoned: its release waited on the sink")
	}
	if _, pending := run.Annotations[pendingTerminal]; !pending {
		t.Fatal("the terminal delivery is not recorded as pending while the sink hangs")
	}

	close(release)
	eventually(t, "the terminal envelope to land and the run to clear its marker", func() bool {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		_, pending := getRun(t, ns, "run").Annotations[pendingTerminal]
		return !pending
	})
	var s burninv1alpha1.BurnInSink
	if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "slow"}, &s); err != nil {
		t.Fatal(err)
	}
	if s.Status.LastDelivery == nil {
		t.Error("the sink's status does not record the delivery")
	}
}

// HTTPS by default, against a real apiserver: an http:// sink is refused
// unless the operator allows it, a token over http is refused even then, and
// what lands on the sink's status names only the scheme and host.
func TestSinkDelivery_PlainHTTPRefusedUnlessAllowed(t *testing.T) {
	ns := newNamespace(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	url := srv.URL + "/hook/PATHSECRET?sig=QUERYSECRET"

	create(t, webhookSinkObj(ns, "plain", url, nil))
	sinkStatus := func(name string) burninv1alpha1.BurnInSinkStatus {
		var s burninv1alpha1.BurnInSink
		if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &s); err != nil {
			t.Fatal(err)
		}
		return s.Status
	}

	for _, c := range []struct {
		name   string
		policy sink.TransportPolicy
	}{
		{"default", sink.TransportPolicy{}},
		{"allowed", sink.TransportPolicy{AllowPlainHTTP: true}},
	} {
		s := &burninv1alpha1.BurnInSink{}
		if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "plain"}, s); err != nil {
			t.Fatal(err)
		}
		d, err := sink.Build(context.Background(), admin, s, time.Second, c.policy)
		if c.policy.AllowPlainHTTP {
			if err != nil {
				t.Fatalf("%s: refused: %v", c.name, err)
			}
			if strings.Contains(d.Describe(), "SECRET") {
				t.Errorf("%s: Describe leaks the path or query: %q", c.name, d.Describe())
			}
			continue
		}
		if err == nil || !sink.IsPermanent(err) || !strings.Contains(err.Error(), "--sink-allow-plain-http") {
			t.Fatalf("%s: http:// = %v, want a permanent refusal naming the flag", c.name, err)
		}
	}

	// The same refusal, through the outbox, recorded on the sink's status.
	create(t,
		webhookSinkObj(ns, "tokened", url, func(w *burninv1alpha1.WebhookSink) {
			w.TokenSecretRef = &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "absent"}, Key: "token"}
		}),
		customTest(ns, "a", nil),
		profile(ns, "acceptance", []string{"tokened"}, burninv1alpha1.ProfileTest{TestRef: "a"}),
	)
	node := nodeName(t, "plain-http")
	newNode(t, node)
	create(t, runFor(ns, "run", "acceptance", []string{node}, nil))
	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	r := d.reconcilerOver(admin)
	r.Outbox = &controller.DeliveryOutbox{Client: admin, Policy: sink.TransportPolicy{AllowPlainHTTP: true}}
	startOutbox(t, r.Outbox)
	d.run("run", 40)

	eventually(t, "the refusal to be recorded on the sink", func() bool {
		return sinkStatus("tokened").LastError != ""
	})
	st := sinkStatus("tokened")
	if !strings.Contains(st.LastError, "credential over plain HTTP") {
		t.Errorf("lastError = %q, want the plain-HTTP credential refusal", st.LastError)
	}
	if strings.Contains(st.LastError, "SECRET") {
		t.Errorf("lastError quotes the URL beyond its host: %q", st.LastError)
	}
	if hits.Load() != 0 {
		t.Errorf("the receiver was contacted %d times; a token sink over http must never connect", hits.Load())
	}
}

// pendingCheckpoint is the annotation a run carries while its latest
// checkpoint is owed to a sink.
const pendingCheckpoint = "burnin.glimmer.ai/pending-checkpoint-delivery"

// switchableReceiver answers 503 until healthy is set, and records the
// checkpoint sequences it accepted.
type switchableReceiver struct {
	*httptest.Server
	healthy atomic.Bool
	hits    atomic.Int32
	mu      sync.Mutex
	seqs    []int64
	ids     map[string]bool
	// sequence is the envelope sequence each accepted deliveryId carried.
	sequence map[string]int64
}

func newSwitchableReceiver(t *testing.T) *switchableReceiver {
	r := &switchableReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.hits.Add(1)
		if !r.healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var env contract.Envelope
		_ = json.NewDecoder(req.Body).Decode(&env)
		r.mu.Lock()
		if env.Reason == contract.ReasonCheckpoint {
			r.seqs = append(r.seqs, int64(env.CheckpointSequence))
		}
		if r.ids == nil {
			r.ids = map[string]bool{}
		}
		r.ids[env.DeliveryID] = true
		if r.sequence == nil {
			r.sequence = map[string]int64{}
		}
		r.sequence[env.DeliveryID] = env.Sequence
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *switchableReceiver) gotCheckpoint(seq string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.seqs {
		if strconv.FormatInt(s, 10) == seq {
			return true
		}
	}
	return false
}

func (r *switchableReceiver) got(deliveryID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ids[deliveryID]
}

func (r *switchableReceiver) sequenceOf(deliveryID string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sequence[deliveryID]
}

// owedSequence is the sequence status.pendingDeliveries records for one entry.
func owedSequence(run *burninv1alpha1.BurnInRun, reason, key string) int64 {
	for _, pd := range run.Status.PendingDeliveries {
		if pd.Reason == reason && pd.Key == key {
			return pd.Sequence
		}
	}
	return 0
}

// Issue #635, against a real apiserver: the Running change and a
// TestCompleted owed when the manager goes away are recorded in
// status.pendingDeliveries through the real status subresource and CRD
// schema, survive the restart, and are re-sent by a new reconciler with a new,
// empty outbox under the same deliveryId — without moving the run.
func TestSinkDelivery_OwedEnvelopesReplayedAfterRestart(t *testing.T) {
	ns := newNamespace(t)
	done, busy := nodeName(t, "owed-done"), nodeName(t, "owed-busy")
	newNode(t, done)
	newNode(t, busy)
	recv := newSwitchableReceiver(t)

	create(t,
		webhookSinkObj(ns, "results", recv.URL, nil),
		customTest(ns, "a", nil),
		profile(ns, "acceptance", []string{"results"}, burninv1alpha1.ProfileTest{TestRef: "a"}),
		runFor(ns, "run", "acceptance", []string{done, busy}, nil),
	)
	d := newDriver(t, ns)
	d.script("a@"+done, script{stdout: "miscompares=0\n"})
	d.script("a@"+busy, script{stdout: "miscompares=0\n", linger: true})
	r := d.reconcilerOver(admin)
	r.Outbox = &controller.DeliveryOutbox{
		Client:      admin,
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		BaseBackoff: time.Hour, MaxBackoff: time.Hour, // one attempt, then it waits
	}
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = r.Outbox.Start(ctx); close(stopped) }()
	t.Cleanup(func() { stop(); <-stopped })

	completed := "a/" + done
	owes := func(run *burninv1alpha1.BurnInRun, reason, key string) bool {
		for _, pd := range run.Status.PendingDeliveries {
			if pd.Reason == reason && pd.Key == key {
				return true
			}
		}
		return false
	}
	var run *burninv1alpha1.BurnInRun
	for i := 0; i < 20; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		d.playKubelet("run")
		run = getRun(t, ns, "run")
		if owes(run, string(contract.ReasonTestCompleted), completed) {
			break
		}
	}
	if run.Status.Phase != burninv1alpha1.RunRunning {
		t.Fatalf("phase = %q, want Running while %s lingers: %s", run.Status.Phase, busy, summarise(run))
	}
	if !owes(run, string(contract.ReasonPhaseChanged), "Running") || !owes(run, string(contract.ReasonTestCompleted), completed) {
		t.Fatalf("status.pendingDeliveries = %+v, want Running and %s owed while the sink is down",
			run.Status.PendingDeliveries, completed)
	}
	if c := meta.FindStatusCondition(run.Status.Conditions, "SinkDeliveryPending"); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("SinkDeliveryPending = %+v, want True while deliveries are owed", c)
	}
	// Issue #1161: each owed entry carries the sequence it was assigned, and
	// the CRD schema keeps it (a field it lacked would be pruned here).
	runningSeq := owedSequence(run, string(contract.ReasonPhaseChanged), "Running")
	completedSeq := owedSequence(run, string(contract.ReasonTestCompleted), completed)
	if runningSeq != 1 || completedSeq != 2 || run.Status.DeliverySequence != 2 {
		t.Errorf("owed sequences Running=%d %s=%d, deliverySequence=%d; want 1, 2 and 2",
			runningSeq, completed, completedSeq, run.Status.DeliverySequence)
	}
	eventually(t, "the first manager to try the sink", func() bool { return recv.hits.Load() > 0 })

	// The manager goes away; the sink recovers while nobody is running.
	stop()
	<-stopped
	recv.healthy.Store(true)

	r2 := d.reconcilerOver(admin)
	r2.Outbox = &controller.DeliveryOutbox{Client: admin, Policy: sink.TransportPolicy{AllowPlainHTTP: true}}
	startOutbox(t, r2.Outbox)
	eventually(t, "the owed envelopes to land and be struck off", func() bool {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		return len(getRun(t, ns, "run").Status.PendingDeliveries) == 0
	})
	run = getRun(t, ns, "run")
	for _, id := range []string{
		contract.NewDeliveryID(string(run.UID), contract.ReasonPhaseChanged, "Running"),
		contract.NewDeliveryID(string(run.UID), contract.ReasonTestCompleted, completed),
	} {
		if !recv.got(id) {
			t.Errorf("deliveryId %s was struck off but never accepted by the sink", id)
		}
	}
	// The replay carries the sequences the first manager assigned.
	if got := recv.sequenceOf(contract.NewDeliveryID(string(run.UID), contract.ReasonPhaseChanged, "Running")); got != runningSeq {
		t.Errorf("replayed Running carried sequence %d, want %d", got, runningSeq)
	}
	if got := recv.sequenceOf(contract.NewDeliveryID(string(run.UID), contract.ReasonTestCompleted, completed)); got != completedSeq {
		t.Errorf("replayed %s carried sequence %d, want %d", completed, got, completedSeq)
	}
	if run.Status.Phase != burninv1alpha1.RunRunning {
		t.Errorf("phase = %q; replaying a delivery must not move the run", run.Status.Phase)
	}
	if c := meta.FindStatusCondition(run.Status.Conditions, "SinkDeliveryPending"); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("SinkDeliveryPending = %+v, want False once everything settled", c)
	}
}

// A checkpoint owed when the manager goes away survives the restart, against
// a real apiserver: the marker is written through the real metadata path, and
// a new reconciler with a new, empty outbox replays it.
func TestSinkDelivery_CheckpointReplayedAfterRestart(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "ckpt-restart")
	newNode(t, node)
	recv := newSwitchableReceiver(t)

	create(t,
		webhookSinkObj(ns, "results", recv.URL, nil),
		customTest(ns, "soak", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.DurationSeconds = 3600
			bt.Spec.CheckpointIntervalSeconds = int32p(60)
		}),
		profile(ns, "acceptance", []string{"results"}, burninv1alpha1.ProfileTest{TestRef: "soak"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n", linger: true})
	r := d.reconcilerOver(admin)
	r.Outbox = &controller.DeliveryOutbox{
		Client:      admin,
		Policy:      sink.TransportPolicy{AllowPlainHTTP: true},
		BaseBackoff: time.Hour, MaxBackoff: time.Hour, // one attempt, then it waits
	}
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = r.Outbox.Start(ctx); close(stopped) }()
	t.Cleanup(func() { stop(); <-stopped })

	var seq string
	for i := 0; i < 20 && seq == ""; i++ {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		d.playKubelet("run")
		d.advanceClock(90 * time.Second)
		seq = getRun(t, ns, "run").Annotations[pendingCheckpoint]
	}
	if seq == "" {
		t.Fatalf("no checkpoint was marked pending while the sink was down: %s", summarise(getRun(t, ns, "run")))
	}
	// Issue #1161: the checkpoint's envelope sequence is persisted with it.
	owedRun := getRun(t, ns, "run")
	cd := owedRun.Status.CheckpointDelivery
	if cd == nil || strconv.FormatInt(cd.Checkpoint, 10) != seq || cd.Sequence <= 1 {
		t.Fatalf("status.checkpointDelivery = %+v, want checkpoint %s with a sequence after Running's", cd, seq)
	}
	eventually(t, "the first manager to try the sink", func() bool { return recv.hits.Load() > 0 })

	// The manager goes away; the sink recovers while nobody is running.
	stop()
	<-stopped
	recv.healthy.Store(true)

	r2 := d.reconcilerOver(admin)
	r2.Outbox = &controller.DeliveryOutbox{Client: admin, Policy: sink.TransportPolicy{AllowPlainHTTP: true}}
	startOutbox(t, r2.Outbox)
	eventually(t, "the replayed checkpoint to land and its marker to clear", func() bool {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		_, pending := getRun(t, ns, "run").Annotations[pendingCheckpoint]
		return recv.gotCheckpoint(seq) && !pending
	})
	if got := recv.sequenceOf(contract.NewDeliveryID(string(owedRun.UID), contract.ReasonCheckpoint, seq)); got != cd.Sequence {
		t.Errorf("replayed checkpoint %s carried sequence %d, want the %d assigned before the restart", seq, got, cd.Sequence)
	}
}

// A sink that never answers, against a real apiserver: its breaker opens and
// says so on the sink's status (through the CRD's real schema and status
// subresource), and once MaxAge has passed since the run finished the terminal
// delivery is given up — recorded on the run, the marker cleared, the verdict
// untouched.
func TestSinkDelivery_BreakerAndMaxAge(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "dead-sink")
	newNode(t, node)
	recv := newSwitchableReceiver(t)

	create(t,
		webhookSinkObj(ns, "dead", recv.URL, nil),
		customTest(ns, "a", nil),
		profile(ns, "acceptance", []string{"dead"}, burninv1alpha1.ProfileTest{TestRef: "a"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\n"})
	r := d.reconcilerOver(admin)
	r.Outbox = &controller.DeliveryOutbox{
		Client:           admin,
		Policy:           sink.TransportPolicy{AllowPlainHTTP: true},
		BreakerThreshold: 2,
		BreakerCooldown:  time.Hour,
		MaxAge:           3 * time.Second,
		BaseBackoff:      10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
	}
	startOutbox(t, r.Outbox)
	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}

	eventually(t, "the sink's breaker to open on its status", func() bool {
		var s burninv1alpha1.BurnInSink
		if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "dead"}, &s); err != nil {
			t.Fatal(err)
		}
		c := meta.FindStatusCondition(s.Status.Conditions, "CircuitOpen")
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == "Open"
	})
	eventually(t, "the terminal delivery to be given up at MaxAge", func() bool {
		if _, err := d.reconcile("run"); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		_, pending := getRun(t, ns, "run").Annotations[pendingTerminal]
		return !pending
	})
	run = getRun(t, ns, "run")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Errorf("phase = %q; giving up a delivery must not touch the verdict", run.Status.Phase)
	}
	c := meta.FindStatusCondition(run.Status.Conditions, "TerminalDeliveryFailed")
	if c == nil || c.Reason != "DeliveryMaxAgeExceeded" {
		t.Errorf("TerminalDeliveryFailed = %+v, want reason DeliveryMaxAgeExceeded", c)
	}
}
