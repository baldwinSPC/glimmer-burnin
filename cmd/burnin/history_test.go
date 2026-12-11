package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixture writes two finished runs of one node: a failure, then a pass.
func historyFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mk := func(uid, phase, sent, testPhase string) string {
		return `{"version":"burnin.glimmer.ai/v1alpha1","baseline":false,"deliveryId":"d-` + uid + `","reason":"RunPhaseChanged",` +
			`"sentAt":"` + sent + `","run":{"namespace":"ns","name":"r-` + uid + `","uid":"` + uid + `"},"phase":"` + phase + `",` +
			`"fingerprint":{"n1":"model=h100"},"results":[{"name":"gemm","kind":"Gemm","scope":"Node","phase":"` + testPhase + `",` +
			`"nodes":["n1"],"finishedAt":"` + sent + `","metrics":{"bandwidthGbps":"97.5"}}],"summary":{"passed":0,"failed":0,"errored":0,"skipped":0}}`
	}
	files := map[string]string{
		"a/001.json": mk("u1", "Failed", "2026-01-10T00:00:00Z", "Failed"),
		"b/002.json": mk("u2", "Passed", "2026-02-10T00:00:00Z", "Passed"),
		"notes.txt":  "not json, skipped",
	}
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestHistoryIngestQueryDashboard(t *testing.T) {
	src, store := historyFixture(t), filepath.Join(t.TempDir(), "store")

	if err := runHistory([]string{"ingest", "--store", store, src}); err != nil {
		t.Fatal(err)
	}
	// Idempotent.
	if err := runHistory([]string{"ingest", "--store", store, src}); err != nil {
		t.Fatal(err)
	}

	points, runs, err := loadHistory(store, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 || len(runs) != 2 {
		t.Fatalf("points=%d runs=%d, want 2 and 2 (re-ingest must not double)", len(points), len(runs))
	}
	if points[0].Metric != "bandwidthGbps" || points[0].Model != "h100" || points[0].Unit != "Gbps" {
		t.Errorf("first point = %+v", points[0])
	}
	if b, _ := json.Marshal(runs[0]); !strings.Contains(string(b), `"outcome":"Failed"`) {
		t.Errorf("first run should be the failure: %s", b)
	}

	out := filepath.Join(t.TempDir(), "fleet.html")
	if err := runHistory([]string{"dashboard", "--store", store, "--out", out, "--since", "2026-01-01"}); err != nil {
		t.Fatal(err)
	}
	html, _ := os.ReadFile(out)
	if !strings.Contains(string(html), "h100") || !strings.Contains(string(html), "<svg") {
		t.Error("dashboard lacks the model or a chart")
	}

	if err := runHistory([]string{"query", "--store", store, "--node", "n1", "--since", "2026-02-01"}); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryRefusesWhatIsNotAnEnvelope(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte(`{"node":"n1","phase":"Passed"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(t.TempDir(), "store")
	if err := runHistory([]string{"ingest", "--store", store, dir}); err == nil {
		t.Fatal("JSON that is not an envelope must fail the ingest")
	}
	if _, err := os.Stat(store); err == nil {
		t.Error("a failed ingest created a store")
	}
	if err := runHistory([]string{"query", "--store", store}); err == nil {
		t.Error("querying a store that does not exist must be an error, not empty history")
	}
	// A bare word is a node name, so it is a query, and a missing store fails.
	if err := runHistory([]string{"bogus", "--store", store}); err == nil {
		t.Error("history <node> on a missing store must fail")
	}
	if err := runHistory([]string{"--bogus"}); err == nil {
		t.Error("unknown option must fail")
	}
}

func TestHistoryIngestFindsEnvelopesSubdirAndNodeAlias(t *testing.T) {
	root := t.TempDir()
	src := historyFixture(t)
	// A results directory: run.json beside envelopes/.
	if err := os.WriteFile(filepath.Join(root, "run.json"), []byte(`{"node":"n1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "b"), filepath.Join(root, "envelopes")); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(t.TempDir(), "store")
	if err := runHistory([]string{"ingest", "--store", store, root}); err != nil {
		t.Fatalf("a results directory should ingest from envelopes/: %v", err)
	}
	if err := runHistory([]string{"n1", "--store", store}); err != nil {
		t.Fatal(err)
	}
	_, runs, err := loadHistory(store, time.Time{}, time.Time{})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%d err=%v", len(runs), err)
	}
}
