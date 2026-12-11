package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/internal/integrate"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/history"
)

func writeIntegrateEnv(t *testing.T, dir, file string, e contract.Envelope) {
	t.Helper()
	b, _ := json.Marshal(e)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func passedEnvelope(node string) contract.Envelope {
	return contract.Envelope{
		Version: contract.Version, DeliveryID: "d1", Reason: contract.ReasonPhaseChanged,
		SentAt: time.Now().UTC(), Phase: "Passed",
		Run: contract.RunRef{Namespace: "burnin", Name: "r", UID: "uid-1"},
		Results: []contract.TestResult{{Name: "smoke", Kind: "ComputeSmoke", Scope: "Node", Phase: "Passed",
			Nodes: []string{node}, Applied: []contract.AppliedGate{{Metric: "m", Comparison: ">=", Value: "1"}}}},
	}
}

type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) server(t *testing.T) *httptest.Server {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		r.mu.Lock()
		r.calls = append(r.calls, req.Method+" "+req.URL.RequestURI())
		r.mu.Unlock()
		switch req.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"count":1,"results":[{"id":3,"name":"gpu-01","custom_fields":{}}]}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	integrateHTTPClient = srv.Client()
	t.Cleanup(func() { integrateHTTPClient = nil })
	return srv
}

func credFile(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "cred")
	if err := os.WriteFile(p, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestIntegrateIsADryRunUnlessApplied(t *testing.T) {
	t.Setenv("BURNIN_INTEGRATE_CREDENTIAL", "")
	dir := t.TempDir()
	// A results directory: the envelope sits beside unrelated JSON.
	writeIntegrateEnv(t, filepath.Join(dir, "envelopes"), "001-RunPhaseChanged.json", passedEnvelope("gpu-01"))
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"files":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	srv := rec.server(t)

	if err := runIntegrate([]string{"netbox", "--url", srv.URL, "--credential-file", credFile(t), dir}); err != nil {
		t.Fatal(err)
	}
	for _, c := range rec.calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Fatalf("a dry run sent %s", c)
		}
	}

	rec.calls = nil
	if err := runIntegrate([]string{"netbox", "--url", srv.URL, "--credential-file", credFile(t), "--apply", dir}); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 2 || !strings.HasPrefix(rec.calls[1], "PATCH /api/dcim/devices/3/") {
		t.Fatalf("calls: %v", rec.calls)
	}
}

func TestIntegrateRefusesPlainHTTPAndAMissingCredential(t *testing.T) {
	dir := t.TempDir()
	writeIntegrateEnv(t, dir, "e.json", passedEnvelope("gpu-01"))
	t.Setenv("BURNIN_INTEGRATE_CREDENTIAL", "")
	if err := runIntegrate([]string{"netbox", "--url", "https://x.example", dir}); err == nil {
		t.Error("no credential accepted")
	}
	t.Setenv("BURNIN_INTEGRATE_CREDENTIAL", "tok")
	if err := runIntegrate([]string{"netbox", "--url", "http://x.example", dir}); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("http accepted: %v", err)
	}
	if err := runIntegrate([]string{"netbox", "--url", "https://x.example", "--credential-file", credFile(t), dir}); err == nil {
		t.Error("file and environment together accepted")
	}
	if err := runIntegrate([]string{"nope", "--url", "https://x.example", dir}); err == nil {
		t.Error("unknown target accepted")
	}
}

func TestIntegrateReadsStdinAndIgnoresCheckpointsAndUnknownVersions(t *testing.T) {
	cp := passedEnvelope("gpu-01")
	cp.Reason, cp.Phase, cp.DeliveryID = contract.ReasonCheckpoint, "Running", "cp"
	good := passedEnvelope("gpu-01")
	foreign := `{"version":"someone.else/v9","phase":"Passed"}`

	var in bytes.Buffer
	for _, v := range []any{cp, good} {
		b, _ := json.Marshal(v)
		in.Write(b)
		in.WriteByte('\n')
	}
	in.WriteString(foreign)

	envs, err := readIntegrateEnvelopes([]string{"-"}, &in)
	if err != nil {
		t.Fatal(err)
	}
	if len(envs) != 2 {
		t.Fatalf("want the 2 contract-version documents, got %d", len(envs))
	}
}

func TestIntegrateReportsEveryNodeAndFailsIfOneFails(t *testing.T) {
	t.Setenv("BURNIN_INTEGRATE_CREDENTIAL", "tok")
	dir := t.TempDir()
	e := passedEnvelope("gpu-01")
	e.Results[0].Nodes = []string{"gpu-01", "gpu-missing"}
	writeIntegrateEnv(t, dir, "e.json", e)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") == "gpu-01" {
			_, _ = io.WriteString(w, `{"results":[{"id":3,"name":"gpu-01","custom_fields":{}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()
	integrateHTTPClient = srv.Client()
	defer func() { integrateHTTPClient = nil }()

	err := runIntegrate([]string{"netbox", "--url", srv.URL, dir})
	var ex *exitErr
	if err == nil || !asExit(err, &ex) || ex.code != exitError {
		t.Fatalf("want exit %d, got %v", exitError, err)
	}
}

func asExit(err error, ex **exitErr) bool {
	e, ok := err.(*exitErr)
	if ok {
		*ex = e
	}
	return ok
}

func TestNameMapRenamesTheLookup(t *testing.T) {
	t.Setenv("BURNIN_INTEGRATE_CREDENTIAL", "tok")
	dir := t.TempDir()
	writeIntegrateEnv(t, dir, "e.json", passedEnvelope("gpu-01"))
	mapFile := filepath.Join(t.TempDir(), "map")
	if err := os.WriteFile(mapFile, []byte("gpu-01 gpu-01.dc1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var asked string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("name")
		_, _ = io.WriteString(w, `{"results":[{"id":3,"name":"gpu-01.dc1","custom_fields":{}}]}`)
	}))
	defer srv.Close()
	integrateHTTPClient = srv.Client()
	defer func() { integrateHTTPClient = nil }()
	if err := runIntegrate([]string{"netbox", "--url", srv.URL, "--name-map", mapFile, dir}); err != nil {
		t.Fatal(err)
	}
	if asked != "gpu-01.dc1" {
		t.Errorf("looked up %q", asked)
	}
}

func TestGateExitCodes(t *testing.T) {
	store := t.TempDir()
	e := passedEnvelope("gpu-01")
	e.Results = append(e.Results, contract.TestResult{Name: "fingerprint", Kind: "FingerprintProbe", Scope: "Node",
		Phase: "Passed", Nodes: []string{"gpu-01"},
		Metrics: map[string]string{"gpuSerialDigests": integrate.SerialDigest("GPU-A")}})
	if _, err := history.Open(store).Append([]*contract.Envelope{&e}); err != nil {
		t.Fatal(err)
	}
	code := func(serial string) int {
		err := runGate([]string{"--store", store, "--serial", serial})
		if err == nil {
			return 0
		}
		var ex *exitErr
		if !asExit(err, &ex) {
			t.Fatalf("%v", err)
		}
		return ex.code
	}
	if c := code("GPU-A"); c != 0 {
		t.Errorf("certified serial: exit %d", c)
	}
	if c := code("GPU-unknown"); c != exitNothingJudged {
		t.Errorf("unseen serial: exit %d", c)
	}
	if c := code("Default string"); c != exitError {
		t.Errorf("placeholder: exit %d", c)
	}
}
