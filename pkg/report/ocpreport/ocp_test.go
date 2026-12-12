package ocpreport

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
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

func input(phase string, baseline bool, results ...contract.TestResult) report.Input {
	return report.Input{
		Envelopes: []*contract.Envelope{{
			Version: contract.Version, DeliveryID: "d1", Reason: contract.ReasonPhaseChanged,
			SentAt: *at("2026-08-06T12:00:00Z"), Phase: phase, Baseline: baseline,
			Run:     contract.RunRef{Namespace: "burnin", Name: "acceptance", UID: "uid-1", Profile: "node-acceptance"},
			Results: results,
		}},
		Nodes: []report.NodeInfo{{Name: "n1", Kernel: "6.8.0", GPUs: []report.GPUInfo{{Index: 0, Model: "GB10", DriverVer: "580.1", Serial: "SN123"}}}},
		Meta:  report.Meta{Generator: "glimmer-burnin", Version: "v0.0.0-test"},
	}
}

var pass = contract.TestResult{
	Name: "compute-smoke", Kind: "compute-smoke", Scope: "Node", Phase: "Passed", Nodes: []string{"n1"},
	StartedAt: at("2026-08-06T11:00:00Z"), FinishedAt: at("2026-08-06T11:05:00Z"),
	Metrics: map[string]string{"throughputTflops": "101.99", "driver": "abc"},
	Applied: []contract.AppliedGate{{Index: 0, Metric: "throughputTflops", Comparison: "GreaterThanOrEqual", Value: "90"}},
}
var fail = contract.TestResult{
	Name: "ib-write-bw", Kind: "ib-write-bw", Scope: "Pair", Phase: "Failed", Nodes: []string{"n1", "n2"},
	Violations: []contract.Violation{{Index: 0, Metric: "bandwidthGbps", Cause: "Measurement", Kind: "Unsatisfied", Reason: "42.1 < 89"}},
}
var errored = contract.TestResult{Name: "thermal", Kind: "thermal", Scope: "Node", Phase: "Error", Nodes: []string{"n1"}, Message: "ImagePullBackOff"}

func render(t *testing.T, in report.Input) []byte {
	t.Helper()
	outs, err := Renderer{}.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	return outs[0].Data
}

func lines(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for i, l := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(l, &m); err != nil {
			t.Fatalf("line %d is not JSON: %v", i, err)
		}
		if int(m["sequenceNumber"].(float64)) != i {
			t.Errorf("line %d has sequenceNumber %v", i, m["sequenceNumber"])
		}
		out = append(out, m)
	}
	return out
}

func runEnd(t *testing.T, b []byte) (string, string) {
	ls := lines(t, b)
	end := ls[len(ls)-1]["testRunArtifact"].(map[string]any)["testRunEnd"].(map[string]any)
	return end["status"].(string), end["result"].(string)
}

func TestGolden(t *testing.T) {
	got := render(t, input("Failed", false, pass, fail, errored))
	const path = "testdata/failed.golden.jsonl"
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

func TestFirstLineIsSchemaVersionAndLinesAreOrdered(t *testing.T) {
	ls := lines(t, render(t, input("Passed", false, pass)))
	sv := ls[0]["schemaVersion"].(map[string]any)
	if sv["major"].(float64) != 2 || sv["minor"].(float64) != 0 {
		t.Errorf("schemaVersion = %v", sv)
	}
}

func TestRunResultMapping(t *testing.T) {
	for _, c := range []struct {
		name         string
		in           report.Input
		status, want string
	}{
		{"all pass", input("Passed", false, pass), "COMPLETE", "PASS"},
		{"failure", input("Failed", false, pass, fail), "COMPLETE", "FAIL"},
		{"error only is not a pass or a fail", input("Failed", false, pass, errored), "ERROR", "NOT_APPLICABLE"},
		{"failure outranks error", input("Failed", false, errored, fail), "COMPLETE", "FAIL"},
		{"baseline gated nothing", input("Passed", true, pass), "SKIP", "NOT_APPLICABLE"},
		{"not final", input("Running", false, pass), "ERROR", "NOT_APPLICABLE"},
		{"no results", input("Passed", false), "SKIP", "NOT_APPLICABLE"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, res := runEnd(t, render(t, c.in))
			if st != c.status || res != c.want {
				t.Errorf("got %s/%s, want %s/%s", st, res, c.status, c.want)
			}
		})
	}
}

func TestErrorEmitsNoDiagnosis(t *testing.T) {
	out := string(render(t, input("Failed", false, errored)))
	if strings.Contains(out, `"diagnosis"`) {
		t.Error("an Error step carried a diagnosis; the hardware was not judged")
	}
	if !strings.Contains(out, `"status":"ERROR"`) || !strings.Contains(out, `"symptom":"test-error"`) {
		t.Errorf("an Error step is not ERROR with an error artifact:\n%s", out)
	}
}

func TestUnrecognisedPhaseIsNotAPass(t *testing.T) {
	r := contract.TestResult{Name: "x", Phase: "Quarantined", Nodes: []string{"n1"}}
	st, res := runEnd(t, render(t, input("Passed", false, pass, r)))
	if res == "PASS" || st != "ERROR" {
		t.Errorf("got %s/%s", st, res)
	}
}

func TestUncapturedSerialIsOmitted(t *testing.T) {
	in := input("Passed", false, pass)
	in.Nodes[0].GPUs[0].Serial = ""
	if strings.Contains(string(render(t, in)), "serialNumber") {
		t.Error("an uncaptured serial was emitted")
	}
}

func TestNoRunIsAnError(t *testing.T) {
	if _, err := (Renderer{}).Render(report.Input{}); err == nil {
		t.Error("rendered nothing without error")
	}
}

func TestNonFiniteMetricDoesNotBreakTheDocument(t *testing.T) {
	r := pass
	r.Metrics = map[string]string{"a": "NaN", "b": "+Inf", "c": "1.5"}
	lines(t, render(t, input("Passed", false, r))) // must parse
}
