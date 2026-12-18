package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func writeRunDir(t *testing.T, node string, bw float64, i int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), node+strconv.Itoa(i))
	env := contract.Envelope{
		Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		DeliveryID:  "d" + strconv.Itoa(i),
		Run:         contract.RunRef{Namespace: "local", Name: node, UID: node + "-" + strconv.Itoa(i)},
		Fingerprint: map[string]string{node: "kernel=6.11.0 os=Ubuntu 24.04.3 LTS arch=arm64"},
		Results: []contract.TestResult{{Name: "mem", Kind: "memory-bw", Phase: "Passed",
			Metrics: map[string]string{"hostToDeviceBandwidthGBs": strconv.FormatFloat(bw, 'f', 2, 64)}}},
	}
	if err := writeJSON(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"), env); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPromoteThenCompareFromTheCommandLine(t *testing.T) {
	args := []string{"promote"}
	for i, v := range []float64{51.31, 51.44, 51.55, 51.32, 51.52} {
		args = append(args, "--results-dir", writeRunDir(t, "spark-043a", v, i))
	}
	out := filepath.Join(t.TempDir(), "b.json")
	if err := runBaseline(append(args, "--as", "gb10-h2d", "--out", out)); err != nil {
		t.Fatalf("promote: %v", err)
	}
	var b compare.Baseline
	data, _ := os.ReadFile(out)
	if err := json.Unmarshal(data, &b); err != nil || !b.Metrics["mem/hostToDeviceBandwidthGBs"].Enforceable {
		t.Fatalf("baseline = %+v, %v", b, err)
	}
	if err := runBaseline(append(args, "--as", "again", "--out", out)); err == nil {
		t.Error("a baseline file was overwritten")
	}

	ok := writeRunDir(t, "spark-043a", 51.40, 9)
	if err := runCompare([]string{"--baseline", out, "--results-dir", ok, "--enforce"}); err != nil {
		t.Errorf("a normal run failed an enforced compare: %v", err)
	}
	bad := writeRunDir(t, "spark-043a", 44.0, 10)
	err := runCompare([]string{"--baseline", out, "--results-dir", bad, "--enforce"})
	var ex *exitErr
	if err == nil || !errors.As(err, &ex) || ex.code != exitFail {
		t.Errorf("a 14%% drop under --enforce: err=%v, want exit %d", err, exitFail)
	}
	if err := runCompare([]string{"--baseline", out, "--results-dir", bad}); err != nil {
		t.Errorf("without --enforce a regression is reported, not failed: %v", err)
	}
}

func TestCompareRefusesASanitisedResult(t *testing.T) {
	dir := writeRunDir(t, "spark-043a", 51.4, 1)
	if err := os.WriteFile(filepath.Join(dir, sanitizedMarker), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runCompare([]string{"--results-dir", dir, "--peer-results-dir", dir}); err == nil {
		t.Error("compared a sanitised result")
	}
}

// A symlink out of the results directory is refused, not read: the envelope
// walk goes through an os.Root scoped to that directory, so a comparison judges
// only what is in the results it was pointed at.
func TestCompareRefusesASymlinkOutOfTheResultsDir(t *testing.T) {
	dir := writeFirmwareRun(t, "spark-a", "1.0")
	other := writeFirmwareRun(t, "spark-b", "1.0")
	link := filepath.Join(dir, "envelopes", "002-borrowed.json")
	if err := os.Symlink(filepath.Join(other, "envelopes", "001-RunPhaseChanged.json"), link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	if _, err := loadEnvelopes([]string{dir}); err == nil {
		t.Fatal("loadEnvelopes followed a symlink out of the results directory")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if envs, err := loadEnvelopes([]string{dir}); err != nil || len(envs) != 1 {
		t.Fatalf("loadEnvelopes = %d envelopes, %v; want the one real envelope", len(envs), err)
	}
}

func writeFirmwareRun(t *testing.T, node, bios string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), node)
	env := contract.Envelope{
		Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		DeliveryID: "d-" + node,
		Run:        contract.RunRef{Namespace: "local", Name: node, UID: node},
		Results: []contract.TestResult{{Name: "fw", Kind: "fingerprint-probe", Phase: "Passed", Nodes: []string{node},
			Metrics: map[string]string{"systemProductName": "EX-8000", "biosVersion": bios}}},
	}
	if err := writeJSON(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"), env); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCompareFirmwareAcrossARack(t *testing.T) {
	a, b, c := writeFirmwareRun(t, "a", "2.3.4"), writeFirmwareRun(t, "b", "2.3.4"), writeFirmwareRun(t, "c", "2.3.5")
	if err := runCompare([]string{"--firmware", "--results-dir", a, "--results-dir", b, "--enforce"}); err != nil {
		t.Errorf("uniform firmware failed --enforce: %v", err)
	}
	err := runCompare([]string{"--firmware", "--results-dir", a, "--results-dir", b, "--results-dir", c, "--enforce"})
	var ex *exitErr
	if err == nil || !errors.As(err, &ex) || ex.code != exitFail {
		t.Errorf("mixed BIOS under --enforce: err=%v, want exit %d", err, exitFail)
	}
	if err := runCompare([]string{"--firmware", "--results-dir", a, "--peer-results-dir", b}); err == nil {
		t.Error("--firmware accepted --peer-results-dir")
	}
}

func TestCompareDriftFromTheCommandLine(t *testing.T) {
	var args []string
	for i := 0; i < 10; i++ {
		args = append(args, "--results-dir", writeRunDir(t, "spark-043a", 52-0.3*float64(i), i))
	}
	if err := runCompare(append([]string{"--drift", "--json"}, args...)); err != nil {
		t.Errorf("--drift across ten runs: %v", err)
	}
	log := "-----BEGIN BURNIN ARTIFACT telemetry.jsonl application/x-ndjson-----\n" +
		"{\"sampleIntervalS\": 1.000, \"devices\": 1, \"linesPerDeviceMax\": 40}\n"
	for i := 0; i < 40; i++ {
		log += "{\"device\": 0, \"t\": " + strconv.Itoa(i) + ", \"warmup\": false, \"smMHz\": " + strconv.Itoa(2400-i) + "}\n"
	}
	log += "-----END BURNIN ARTIFACT-----\n"
	tel := filepath.Join(t.TempDir(), "thermal-soak.log")
	if err := os.WriteFile(tel, []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	series, err := driftSeries([]string{args[1]}, []string{tel})
	if err != nil || len(series) != 2 || series[1].Key != "thermal-soak/smMHz[device=0]" {
		t.Fatalf("one family over runs and a soak: %+v, %v", series, err)
	}
	if err := runCompare([]string{"--drift", "--telemetry", tel}); err != nil {
		t.Errorf("--drift --telemetry: %v", err)
	}
	for _, bad := range [][]string{
		{"--drift"},
		{"--drift", "--telemetry", tel, "--enforce"},
		{"--drift", "--results-dir", args[1], "--peer-results-dir", args[3]},
		{"--telemetry", tel, "--results-dir", args[1], "--peer-results-dir", args[3]},
	} {
		var ex *exitErr
		if err := runCompare(bad); err == nil || !errors.As(err, &ex) || ex.code != exitError {
			t.Errorf("%v: err=%v, want a usage error", bad, err)
		}
	}
}

// writeSegmentedRun is one burnin run whose thermal-soak was segmented: its
// envelope carries one fold, and its journal (as burnin run lays it out) every
// attempt, the first lost to an interruption and the rest one per segment.
func writeSegmentedRun(t *testing.T, journalUID string, clock func(seg int) float64) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "soak")
	env := contract.Envelope{
		Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		DeliveryID:  "d1",
		Run:         contract.RunRef{Namespace: "local", Name: "node-a", UID: "run-1"},
		Fingerprint: map[string]string{"node-a": "kernel=6.8.0 os=Ubuntu 24.04.3 LTS arch=amd64"},
		Results: []contract.TestResult{{Name: "thermal-soak", Kind: "thermal-soak", Phase: "Passed",
			Metrics:  map[string]string{"smClockMHz": "2347.5", "maxLoadGapSeconds": "7450"},
			Segments: &contract.SegmentSummary{Completed: 8, Required: 8, SegmentSeconds: 900}}},
	}
	if err := writeJSON(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"), env); err != nil {
		t.Fatal(err)
	}
	attempts := []map[string]any{{"Attempt": 1, "Trigger": "Initial", "Phase": "Error",
		"Message": "HostInterrupted: the session ended"}}
	for seg := 0; seg < 8; seg++ {
		attempts = append(attempts, map[string]any{"Attempt": seg + 2, "Trigger": "Segment", "Phase": "Passed",
			"Metrics": map[string]string{"smClockMHz": strconv.FormatFloat(clock(seg), 'f', 1, 64)}})
	}
	journal := map[string]any{"version": 1, "runUID": journalUID, "node": "node-a",
		"settled": []map[string]any{{"Name": "thermal-soak", "Kind": "thermal-soak", "Phase": "Passed",
			"Metrics":  map[string]string{"smClockMHz": "2347.5"},
			"Attempts": attempts,
			"Segments": map[string]any{"required": 8, "completed": 8, "segmentSeconds": 900}}}}
	if err := writeJSON(filepath.Join(dir, journalName), journal); err != nil {
		t.Fatal(err)
	}
	return dir
}

// One segmented run is one point across runs, so --drift --results-dir could
// not see a soak's slope at all; it is fitted across the soak's segments.
func TestCompareDriftAcrossOneRunsSegments(t *testing.T) {
	dir := writeSegmentedRun(t, "run-1", func(seg int) float64 { return 2400 - 30*float64(seg) })
	series, err := driftSeries([]string{dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := compare.Drift(series, compare.Options{DefaultTolerance: 0.05, Alpha: 0.05})
	var clk, gap compare.Result
	for _, r := range rs {
		switch r.Key {
		case "thermal-soak/smClockMHz":
			clk = r
		case "thermal-soak/maxLoadGapSeconds":
			gap = r
		}
	}
	if clk.Outcome != compare.Drifting || clk.Step != "segment" || clk.Points != 8 {
		t.Fatalf("8 segments of a falling clock: %+v", clk)
	}
	if gap.Outcome != compare.InsufficientPrecision {
		t.Errorf("a fold-only metric stays one point across the run: %+v", gap)
	}
	if err := runCompare([]string{"--drift", "--results-dir", dir}); err != nil {
		t.Errorf("--drift over one segmented run: %v", err)
	}

	other := writeSegmentedRun(t, "run-2", func(int) float64 { return 2400 })
	if _, err := driftSeries([]string{other}, nil); err == nil {
		t.Error("read the segments of a journal of another run")
	}
}

// Each segment of a soak files its telemetry under its own attempt, so the
// attempts of one test are given together, each keyed by test and attempt.
func TestCompareDriftAcceptsSeveralAttemptsOfOneSoak(t *testing.T) {
	dir := t.TempDir()
	var tel []string
	for _, attempt := range []string{"attempt-2", "attempt-3"} {
		p := filepath.Join(dir, "artifacts", "thermal-soak", attempt, "telemetry.jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "{\"sampleIntervalS\": 1.000, \"devices\": 1, \"linesPerDeviceMax\": 20}\n"
		for i := 0; i < 20; i++ {
			body += "{\"device\": 0, \"t\": " + strconv.Itoa(i) + ", \"warmup\": false, \"smMHz\": 2400}\n"
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		tel = append(tel, p)
	}
	series, err := driftSeries(nil, tel)
	if err != nil {
		t.Fatalf("two attempts of one soak: %v", err)
	}
	if len(series) != 2 || series[0].Key != "thermal-soak/attempt-2/smMHz[device=0]" ||
		series[1].Key != "thermal-soak/attempt-3/smMHz[device=0]" {
		t.Fatalf("series = %+v", series)
	}
	if err := runCompare([]string{"--drift", "--telemetry", tel[0], "--telemetry", tel[1]}); err != nil {
		t.Errorf("--drift with two attempts: %v", err)
	}
	if _, err := driftSeries(nil, []string{tel[0], tel[0]}); err == nil {
		t.Error("one attempt given twice was merged under one key")
	}
}
