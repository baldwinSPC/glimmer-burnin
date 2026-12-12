package sink

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func otlpEnv(reason contract.Reason, phase string) *contract.Envelope {
	fin := time.Date(2026, 8, 6, 11, 5, 0, 0, time.UTC)
	return &contract.Envelope{
		Version: contract.Version, DeliveryID: "d1", Reason: reason, Phase: phase,
		SentAt: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC),
		Run:    contract.RunRef{Namespace: "burnin", Name: "r", UID: "u"},
		Results: []contract.TestResult{{Name: "t", Kind: "k", Phase: "Failed", Nodes: []string{"n1"},
			FinishedAt: &fin}},
	}
}

type captured struct {
	mu    sync.Mutex
	paths []string
	auth  []string
	body  map[string]string
}

func otlpServer(t *testing.T, status int) (*httptest.Server, *captured) {
	c := &captured{body: map[string]string{}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.paths = append(c.paths, r.URL.Path)
		c.auth = append(c.auth, r.Header.Get("Authorization"))
		c.body[r.URL.Path] = string(b)
		c.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(s.Close)
	return s, c
}

func TestOTLPPostsMetricsAndVerdictLogs(t *testing.T) {
	srv, got := otlpServer(t, 200)
	o, err := NewOTLP(srv.URL+"/", "", false, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Deliver(context.Background(), otlpEnv(contract.ReasonPhaseChanged, "Failed")); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.paths, ",") != "/v1/metrics,/v1/logs" {
		t.Errorf("paths = %v", got.paths)
	}
	if !strings.Contains(got.body["/v1/logs"], "burnin.run.settled") {
		t.Errorf("no run.settled log: %s", got.body["/v1/logs"])
	}

	// A test settling logs that test; a checkpoint is progress and logs nothing.
	got.paths = nil
	if err := o.Deliver(context.Background(), otlpEnv(contract.ReasonTestCompleted, "Running")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.body["/v1/logs"], "burnin.test.settled") {
		t.Error("no test.settled log")
	}
	got.paths = nil
	if err := o.Deliver(context.Background(), otlpEnv(contract.ReasonCheckpoint, "Running")); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.paths, ",") != "/v1/metrics" {
		t.Errorf("checkpoint paths = %v", got.paths)
	}
}

func TestOTLPNeverSendsACredentialOverPlainHTTP(t *testing.T) {
	srv, got := otlpServer(t, 200)
	_, err := NewOTLP(srv.URL, "secret", false, time.Second)
	if err == nil || !IsPermanent(err) {
		t.Fatalf("a token with an http endpoint was accepted: %v", err)
	}
	if len(got.paths) != 0 {
		t.Error("a request was made")
	}
	if _, err := NewOTLP("https://collector.example:4318", "secret", false, time.Second); err != nil {
		t.Errorf("https with a token was refused: %v", err)
	}
}

func TestOTLPRejectsBadEndpoints(t *testing.T) {
	for _, u := range []string{"", "ftp://x", "http://", "collector:4318", "https://user:pw@host"} {
		if _, err := NewOTLP(u, "", false, time.Second); err == nil || !IsPermanent(err) {
			t.Errorf("%q accepted or not permanent: %v", u, err)
		}
	}
}

func TestOTLPStatusClassification(t *testing.T) {
	for status, permanent := range map[int]bool{400: true, 401: true, 429: false, 503: false} {
		srv, _ := otlpServer(t, status)
		o, _ := NewOTLP(srv.URL, "", false, time.Second)
		err := o.Deliver(context.Background(), otlpEnv(contract.ReasonCheckpoint, "Running"))
		if err == nil || IsPermanent(err) != permanent {
			t.Errorf("status %d: err=%v permanent=%v, want permanent=%v", status, err, IsPermanent(err), permanent)
		}
	}
}
