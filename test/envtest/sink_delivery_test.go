package envtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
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
