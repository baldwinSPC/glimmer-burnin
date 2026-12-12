package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
)

func TestAgentRefusesArguments(t *testing.T) {
	err := runAgent([]string{"--socket=/nonexistent/a.sock", "stray"})
	if err == nil || !strings.Contains(err.Error(), "no arguments") {
		t.Fatalf("runAgent with a positional argument = %v, want a refusal before anything starts", err)
	}
	err = runAgent([]string{"window", "stray"})
	if err == nil || !strings.Contains(err.Error(), "no arguments") {
		t.Fatalf("runAgent window with a positional argument = %v, want a refusal", err)
	}
	err = runAgent([]string{"window", "--since=yesterday"})
	if err == nil || !strings.Contains(err.Error(), "--since") {
		t.Fatalf("runAgent window with an unparseable --since = %v, want a refusal", err)
	}
}

// fakeAgent serves the window API the way pkg/nodeagent does, with canned
// aggregates, and records what it was asked.
type fakeAgent struct {
	mu             sync.Mutex
	opened, closed []string
}

func (f *fakeAgent) seen() (opened, closed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.opened...), append([]string(nil), f.closed...)
}

func (f *fakeAgent) serve(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	opened := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/windows", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.opened = append(f.opened, r.URL.Query().Get("test")+"#"+r.URL.Query().Get("attempt")+"@"+r.URL.Query().Get("since"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(nodeagent.WindowResult{Schema: nodeagent.WindowSchema, ID: "w1", Opened: opened})
	})
	mux.HandleFunc("POST /v1/windows/{id}/close", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.closed = append(f.closed, r.PathValue("id"))
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(nodeagent.WindowResult{
			Schema: nodeagent.WindowSchema, ID: "w1", Opened: opened, Closed: opened.Add(time.Minute), Samples: 60,
			Metrics: map[string]string{"nodeEdacCorrectedErrors": "3", "nodeNvmeTempC": "n/a"},
			Reasons: map[string]string{"nodeNvmeTempC": "no NVMe controller on this node"},
		})
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// The sidecar opens its window, with the run's start, when it starts and
// closes it only when told to stop, which is when the runner has exited; the
// aggregates become its termination message.
func TestAgentWindowLeavesTheAggregatesAsItsTerminationMessage(t *testing.T) {
	f := &fakeAgent{}
	sock := f.serve(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan []byte, 1)
	var log bytes.Buffer
	go func() {
		done <- agentWindow(ctx, nodeagent.Client{Socket: sock, Timeout: time.Second}, "thermal-soak", 2, time.Date(2026, 12, 12, 9, 30, 0, 0, time.UTC), &log)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for o, _ := f.seen(); len(o) == 0 && time.Now().Before(deadline); o, _ = f.seen() {
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("the sidecar ended before it was stopped")
	default:
	}
	stop()
	msg := <-done
	term, err := nodeagent.DecodeTermination(string(msg))
	if err != nil {
		t.Fatal(err)
	}
	if term.Unavailable != "" || term.Samples != 60 || term.Metrics["nodeEdacCorrectedErrors"] != "3" || term.Metrics["nodeNvmeTempC"] != "n/a" {
		t.Errorf("termination = %+v", term)
	}
	if opened, closed := f.seen(); len(opened) != 1 || opened[0] != "thermal-soak#2@2026-12-12T09:30:00Z" || len(closed) != 1 {
		t.Errorf("agent saw opens %v closes %v", opened, closed)
	}
	if !strings.Contains(log.String(), "no NVMe controller") {
		t.Errorf("the log does not carry the reasons: %s", log.String())
	}
}

// No agent: the sidecar still waits for the runner, then reports the window
// unavailable with the reason. It never invents a value.
func TestAgentWindowWithNoAgentReportsUnavailable(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	msg := agentWindow(ctx, nodeagent.Client{Socket: filepath.Join(t.TempDir(), "absent.sock"), Timeout: time.Second}, "t", 1, time.Time{}, &bytes.Buffer{})
	term, err := nodeagent.DecodeTermination(string(msg))
	if err != nil {
		t.Fatal(err)
	}
	if term.Unavailable == "" || len(term.Metrics) != 0 {
		t.Errorf("termination with no agent = %+v, want unavailable and no metrics", term)
	}
}
