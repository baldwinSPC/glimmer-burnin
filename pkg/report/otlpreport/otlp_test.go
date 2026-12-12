package otlpreport

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

var update = flag.Bool("update", false, "rewrite golden files")

func at(s string) *time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return &t
}

func input(results ...contract.TestResult) report.Input {
	return report.Input{
		Envelopes: []*contract.Envelope{{
			Version: contract.Version, DeliveryID: "d1", Reason: contract.ReasonPhaseChanged,
			SentAt: *at("2026-08-06T12:00:00Z"), Phase: "Failed",
			Run:     contract.RunRef{Namespace: "burnin", Name: "acceptance", UID: "uid-1", Profile: "node-acceptance"},
			Summary: contract.Summary{Passed: 1, Failed: 1, Errored: 1},
			Results: results,
		}},
		Meta: report.Meta{Generator: "glimmer-burnin", Version: "v0.0.0-test"},
	}
}

var results = []contract.TestResult{
	{Name: "compute-smoke", Kind: "compute-smoke", Scope: "Node", Phase: "Passed", Nodes: []string{"n1"},
		StartedAt: at("2026-08-06T11:00:00Z"), FinishedAt: at("2026-08-06T11:05:00Z"),
		Metrics: map[string]string{"throughputTflops": "101.99", "driver": "abc", "bad": "NaN"}},
	{Name: "ib-write-bw", Kind: "ib-write-bw", Scope: "Pair", Phase: "Failed", Nodes: []string{"n1", "n2"}},
	{Name: "thermal", Kind: "thermal", Scope: "Node", Phase: "Error", Nodes: []string{"n1"}},
}

func render(t *testing.T, in report.Input) []byte {
	t.Helper()
	outs, err := Renderer{}.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	return outs[0].Data
}

func TestGolden(t *testing.T) {
	got := render(t, input(results...))
	const path = "testdata/run.golden.json"
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("output differs from %s (run with -update to accept)\n%s", path, got)
	}
}

func TestErrorAndFailedStayDistinctAndAbsenceIsNotZero(t *testing.T) {
	out := string(render(t, input(results...)))
	for _, p := range []string{`"Failed"`, `"Error"`, `"Passed"`} {
		if !strings.Contains(out, p) {
			t.Errorf("phase %s missing", p)
		}
	}
	if strings.Contains(out, `"bad"`) || strings.Contains(out, `"driver"`) {
		t.Error("a non-numeric metric produced a data point")
	}
	if !json.Valid([]byte(out)) {
		t.Error("not valid JSON")
	}
}

func TestNoRunIsAnError(t *testing.T) {
	if _, err := (Renderer{}).Render(report.Input{}); err == nil {
		t.Error("rendered nothing without error")
	}
}

func TestLogsOnlyForVerdictEvents(t *testing.T) {
	in := input(results...)
	in.Envelopes[0].Reason = contract.ReasonCheckpoint
	if b, _ := Logs(in); b != nil {
		t.Error("a checkpoint produced logs")
	}
	in.Envelopes[0].Reason = contract.ReasonPhaseChanged
	b, err := Logs(in)
	if err != nil || !strings.Contains(string(b), `"burnin.run.settled"`) || !strings.Contains(string(b), `"ERROR"`) {
		t.Errorf("run.settled log wrong: %v\n%s", err, b)
	}
	in.Envelopes[0].Phase = "Running"
	if b, _ := Logs(in); b != nil {
		t.Error("a non-terminal phase change produced logs")
	}
}
