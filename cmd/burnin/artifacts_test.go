package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// soakTelemetry is a thermal-soak log whose one device's clock slides 3 %
// over 200 post-warm-up samples, parsed as burnin run parses it.
func soakTelemetry(t *testing.T) []runner.Artifact {
	t.Helper()
	var b strings.Builder
	b.WriteString("samples_taken=200\n")
	b.WriteString("-----BEGIN BURNIN ARTIFACT telemetry.jsonl application/x-ndjson-----\n")
	b.WriteString("{\"sampleIntervalS\": 0.250, \"devices\": 1, \"linesPerDeviceMax\": 1599}\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "{\"device\": 0, \"t\": %.2f, \"warmup\": false, \"smMHz\": %.0f}\n",
			float64(i)/4, 2400-0.36*float64(i))
	}
	b.WriteString("-----END BURNIN ARTIFACT-----\n")
	b.WriteString("-----BEGIN BURNIN ARTIFACT bad/name.json application/json-----\n{}\n-----END BURNIN ARTIFACT-----\n")
	got := runner.Parse("thermal-soak", b.String(), 0).Artifacts
	if len(got) != 2 {
		t.Fatalf("parsed %d artifacts, want 2", len(got))
	}
	return got
}

func reportWithArtifacts(t *testing.T) localrun.Report {
	rep := sampleReport()
	rep.Results[1].Name = "soak"
	rep.Results[1].Artifacts = soakTelemetry(t)
	return rep
}

// THE GAP THIS CLOSES: burnin run parsed a runner's artifacts and threw them
// away, so a bare-metal soak's telemetry.jsonl never reached the results
// directory and `burnin compare --drift` had nothing to read.
func TestRunFilesArtifactsUnderRawAndSealsThem(t *testing.T) {
	dir := t.TempDir()
	plan := localrun.Plan{Tests: []localrun.PlannedTest{{Name: "smoke"}, {Name: "soak"}}}
	if err := writeResults(dir, reportWithArtifacts(t), nil, plan); err != nil {
		t.Fatal(err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}

	tel := filepath.Join(dir, "raw", "soak", "telemetry.jsonl")
	body, err := os.ReadFile(tel)
	if err != nil {
		t.Fatalf("the telemetry artifact was not filed: %v", err)
	}
	if strings.Contains(string(body), "BEGIN BURNIN") || !strings.HasPrefix(string(body), "{\"sampleIntervalS\"") {
		t.Errorf("filed the fence rather than the payload:\n%.200s", body)
	}

	// The index lists both, the refused name with its reason and no path.
	var index []artifactRecord
	b, err := os.ReadFile(filepath.Join(dir, "raw", artifactsIndex))
	if err != nil || json.Unmarshal(b, &index) != nil || len(index) != 2 {
		t.Fatalf("index %s (%v)", b, err)
	}
	if index[0].Path != "raw/soak/telemetry.jsonl" || index[0].Digest == "" || index[0].Dropped != "" {
		t.Errorf("kept artifact recorded as %+v", index[0])
	}
	if index[1].Path != "" || index[1].Dropped == "" {
		t.Errorf("refused artifact recorded as %+v", index[1])
	}
	if _, err := os.Stat(filepath.Join(dir, "raw", "soak", "bad")); err == nil {
		t.Error("an artifact name with a slash made a directory")
	}

	// Sealed like everything else the run wrote, and an edit is caught.
	if problems, err := verifyDir(dir); err != nil || len(problems) != 0 {
		t.Fatalf("verify: %v %v", problems, err)
	}
	sums, _ := os.ReadFile(filepath.Join(dir, sumsFile))
	if !strings.Contains(string(sums), "  raw/soak/telemetry.jsonl\n") || !strings.Contains(string(sums), "  raw/artifacts.json\n") {
		t.Errorf("SHA256SUMS does not cover the artifacts:\n%s", sums)
	}

	// And compare --drift reads it from there, keyed by the test's name.
	series, err := driftSeries(nil, []string{tel})
	if err != nil || len(series) != 1 || series[0].Key != "soak/smMHz[device=0]" {
		t.Fatalf("drift series %+v (%v)", series, err)
	}
	if err := runCompare([]string{"--drift", "--telemetry", tel}); err != nil {
		t.Errorf("--drift --telemetry on a filed artifact: %v", err)
	}

	if err := os.WriteFile(tel, append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if problems, _ := verifyDir(dir); len(problems) == 0 {
		t.Error("an edited artifact verified clean")
	}
}

func TestEveryRoleFilesItsArtifacts(t *testing.T) {
	// A server end writes no envelope, but its evidence is still about the
	// hardware.
	dir := t.TempDir()
	rz := &localrun.Rendezvous{Role: localrun.RoleServer}
	if err := writeResults(dir, reportWithArtifacts(t), rz, localrun.Plan{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "raw", "soak", "telemetry.jsonl")); err != nil {
		t.Errorf("the server end filed no artifact: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "sidecar", "server-record.json")); strings.Contains(string(b), "smMHz") {
		t.Error("an artifact payload leaked into the server record")
	}
}

func TestNoArtifactsWritesNoIndex(t *testing.T) {
	dir := t.TempDir()
	if err := writeResults(dir, sampleReport(), nil, localrun.Plan{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "raw", artifactsIndex)); err == nil {
		t.Error("an index was written for a run with no artifacts")
	}
}

func TestATelemetryFileInASanitisedResultIsRefused(t *testing.T) {
	dir := t.TempDir()
	if err := writeResults(dir, reportWithArtifacts(t), nil, localrun.Plan{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sanitizedMarker), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := driftSeries(nil, []string{filepath.Join(dir, "raw", "soak", "telemetry.jsonl")}); err == nil {
		t.Error("a telemetry artifact two levels inside a sanitised result was compared")
	}
}

func TestTwoTelemetryFilesWithOneNameAreRefused(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{a, b} {
		if err := writeResults(d, reportWithArtifacts(t), nil, localrun.Plan{}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := driftSeries(nil, []string{
		filepath.Join(a, "raw", "soak", "telemetry.jsonl"),
		filepath.Join(b, "raw", "soak", "telemetry.jsonl"),
	})
	if err == nil || !strings.Contains(err.Error(), "separate invocations") {
		t.Errorf("two series under one key: %v", err)
	}
}

func TestSafePathElement(t *testing.T) {
	for s, want := range map[string]bool{
		"telemetry.jsonl": true, "per-device.json": true, "soak_1": true,
		"": false, ".": false, "..": false, "a/b": false, `a\b`: false, "a b": false, "é": false,
	} {
		if got := safePathElement(s); got != want {
			t.Errorf("safePathElement(%q) = %v, want %v", s, got, want)
		}
	}
}
