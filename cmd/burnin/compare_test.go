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
