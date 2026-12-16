package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

const calibratePredicted = "testdata/calibrate/predicted-node.yaml"

// calibRun is one thresholdless run's measurements.
type calibRun struct {
	h2d, d2h, temp float64
	miscompares    string
	devices        string
}

func cleanRuns() []calibRun {
	h2d := []float64{52.1, 52.4, 51.9, 52.3, 52.2}
	temp := []float64{77, 78, 78, 79, 77}
	var rs []calibRun
	for i := range h2d {
		rs = append(rs, calibRun{h2d: h2d[i], d2h: h2d[i] - 0.4, temp: temp[i], miscompares: "0", devices: "8"})
	}
	return rs
}

// writeCalibRuns writes one results directory per run and returns them.
func writeCalibRuns(t *testing.T, rs []calibRun) []string {
	t.Helper()
	root := t.TempDir()
	var dirs []string
	for i, r := range rs {
		dir := filepath.Join(root, "run"+strconv.Itoa(i))
		f := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
		env := contract.Envelope{
			Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
			DeliveryID:  "d" + strconv.Itoa(i),
			Run:         contract.RunRef{Namespace: "local", Name: "gpu-01", UID: "gpu-01-" + strconv.Itoa(i)},
			Fingerprint: map[string]string{"gpu-01": "kernel=6.8.0 os=Ubuntu 24.04 arch=amd64"},
			Results: []contract.TestResult{
				{Name: "node-memory-bw", Kind: "memory-bw", Phase: "Passed", Metrics: map[string]string{
					"hostToDeviceBandwidthGBs":   f(r.h2d),
					"deviceToHostBandwidthGBs":   f(r.d2h),
					"deviceToDeviceBandwidthGBs": "1800.00",
					"peerReadBandwidthGBs":       "n/a",
				}},
				{Name: "node-gpu-burn", Kind: "gpu-burn", Phase: "Passed", Metrics: map[string]string{
					"miscompares": r.miscompares, "deviceCount": r.devices, "gpuTempC": f(r.temp),
				}},
			},
		}
		if err := writeJSON(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"), env); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

func fixedClock(t *testing.T) {
	t.Helper()
	old := calibrateNow
	calibrateNow = func() time.Time { return time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC) }
	t.Cleanup(func() { calibrateNow = old })
}

func runCalibrateCapturing(t *testing.T, args []string) (stdout string, err error) {
	t.Helper()
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	err = runCalibrate(args)
	w.Close()
	os.Stdout = old
	var b bytes.Buffer
	b.ReadFrom(r)
	return b.String(), err
}

// golden compares got with testdata/calibrate/<name>; UPDATE_GOLDEN=1 rewrites.
func golden(t *testing.T, name, got string) {
	t.Helper()
	goldenAt(t, filepath.Join("testdata", "calibrate", name), got)
}

func goldenAt(t *testing.T, p, got string) {
	t.Helper()
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs from the golden file (UPDATE_GOLDEN=1 to rewrite)\n--- got ---\n%s\n--- want ---\n%s", p, got, want)
	}
}

func TestCalibrateGolden(t *testing.T) {
	fixedClock(t)
	dirs := writeCalibRuns(t, cleanRuns())
	out := filepath.Join(t.TempDir(), "calibrated.yaml")
	args := []string{"-f", calibratePredicted, "--out", out}
	for _, d := range dirs {
		args = append(args, "--results-dir", d)
	}
	stdout, err := runCalibrateCapturing(t, args)
	if err != nil {
		t.Fatalf("calibrate: %v", err)
	}
	doc, _ := os.ReadFile(out)
	// The wrote-line carries a temp path; the diff above it is the golden part.
	diff, _, _ := strings.Cut(stdout, "\nwrote ")
	golden(t, "calibrated-node.golden.yaml", string(doc))
	golden(t, "calibrated-node.diff.golden.txt", diff+"\n")

	if err := runCalibrate(args); err == nil {
		t.Error("an existing --out was overwritten")
	}
}

func TestCalibratedOutputIsASoundCalibratedProfile(t *testing.T) {
	fixedClock(t)
	dirs := writeCalibRuns(t, cleanRuns())
	out := filepath.Join(t.TempDir(), "c.yaml")
	args := []string{"-f", calibratePredicted, "--out", out}
	for _, d := range dirs {
		args = append(args, "--results-dir", d)
	}
	if _, err := runCalibrateCapturing(t, args); err != nil {
		t.Fatal(err)
	}
	s, err := loadSuite([]string{out})
	if err != nil {
		t.Fatalf("the output is not a loadable suite: %v", err)
	}
	for _, o := range []interface{ GetAnnotations() map[string]string }{s.Profiles["node"], s.Tests["node-memory-bw"], s.Tests["node-gpu-burn"]} {
		a := o.GetAnnotations()
		if a[annProvenance()] != "calibrated" || !strings.Contains(a[annCalibration()], `"n":5`) ||
			!strings.Contains(a[annCalibration()], `"date":"2026-12-11"`) || !strings.Contains(a[annCalibration()], `"inputsDigest":"sha256:`) {
			t.Errorf("annotations = %v", a)
		}
		if a[annBasis()] != "" && a[annPredictedBasis()] == "" {
			t.Errorf("the predicted basis was dropped: %v", a)
		}
	}
	th := map[string]api.Threshold{}
	for _, x := range s.Tests["node-gpu-burn"].Spec.Thresholds {
		th[x.Metric] = x
	}
	if g := th["miscompares"]; g.Comparison != contract.EQ || g.Value != "0" {
		t.Errorf("fault counter = %+v, want Equal 0", g)
	}
	// And a calibrated profile cannot be calibrated again.
	_, err = runCalibrateCapturing(t, append([]string{"-f", out, "--out", filepath.Join(t.TempDir(), "x.yaml")}, args[4:]...))
	if err == nil || !strings.Contains(err.Error(), "provenance") {
		t.Errorf("recalibrating a calibrated profile: %v", err)
	}
}

func TestCalibrateRule(t *testing.T) {
	th := func(c contract.Comparison, v string) *contract.Threshold {
		return &contract.Threshold{Metric: "hostToDeviceBandwidthGBs", Comparison: c, Value: v}
	}
	side := func(vals ...float64) []float64 { return vals }
	calibrateGate := func(test string, th *contract.Threshold, v []float64, o calibrateOptions) (calibRow, []string) {
		return calibrateGateOf(test, th, v, o)
	}
	o := calibrateOptions{K: 3, Margin: 0.02, Tolerance: 0.25, MinRuns: 5}

	// p5 of 5 values is 100 + 0.2*(101-100)=100.2? sorted 100,101,102,103,104: h=0.2 -> 100.2.
	// MAD = 1, margin = max(3*1.4826*1, 0.02*102) = 4.4478; floor = 95.75 -> 95.75 (4 sig figs, rounded down).
	row, errs := calibrateGate("t", th(contract.GTE, "50"), side(100, 101, 102, 103, 104), o)
	if len(errs) != 0 || row.Proposed != "95.75" {
		t.Errorf("floor = %q, %v; want 95.75", row.Proposed, errs)
	}
	// Ceiling mirrors it: p95 = 103.8, +4.4478 = 108.2478 -> 108.3 (rounded up).
	row, _ = calibrateGate("t", th(contract.LTE, "200"), side(100, 101, 102, 103, 104), o)
	if row.Proposed != "108.3" {
		t.Errorf("ceiling = %q, want 108.3", row.Proposed)
	}
	// One wild run does not widen the gate: MAD ignores it.
	// p5 is 28 here (the wild run is the minimum); the margin stays 4.4478,
	// where a standard-deviation margin would have been about 40.
	row, _ = calibrateGate("t", th(contract.GTE, "5"), side(100, 101, 102, 103, 10), o)
	if row.Proposed != "23.55" {
		t.Errorf("floor with one wild run = %q, want 23.55", row.Proposed)
	}
	// A steady metric still gets a margin, and a floor never goes below zero.
	row, _ = calibrateGate("t", th(contract.GTE, "1"), side(0.5, 0.5, 0.5, 0.5, 0.5), o)
	if row.Proposed != "0.49" {
		t.Errorf("steady floor = %q, want 0.49 (median less the 2%% margin)", row.Proposed)
	}
	row, _ = calibrateGate("t", th(contract.GTE, "1"), side(0, 0, 0, 0, 0), o)
	if row.Proposed != "0" {
		t.Errorf("zero floor = %q, want 0", row.Proposed)
	}
	// Too few runs is refused, not guessed at.
	if _, errs := calibrateGate("t", th(contract.GTE, "50"), side(100, 101, 102), o); len(errs) != 1 || !strings.Contains(errs[0], "need 5") {
		t.Errorf("3 runs: %v", errs)
	}
	// The predicted gate failing a healthy run is WRONG, not merely OFF.
	if row, _ = calibrateGate("t", th(contract.GTE, "103"), side(100, 101, 102, 103, 104), o); row.Flag != "WRONG" {
		t.Errorf("flag = %q, want WRONG", row.Flag)
	}
	if row, _ = calibrateGate("t", th(contract.GTE, "95.75"), side(100, 101, 102, 103, 104), o); row.Flag != "ok" {
		t.Errorf("flag = %q, want ok", row.Flag)
	}
}

func TestCalibrateRefusesFaultsAndMisuse(t *testing.T) {
	fixedClock(t)
	run := func(rs []calibRun, extra ...string) error {
		out := filepath.Join(t.TempDir(), "c.yaml")
		args := append([]string{"-f", calibratePredicted, "--out", out}, extra...)
		for _, d := range writeCalibRuns(t, rs) {
			args = append(args, "--results-dir", d)
		}
		_, err := runCalibrateCapturing(t, args)
		if err == nil {
			if _, serr := os.Stat(out); serr != nil {
				t.Error("no error and no file")
			}
		} else if _, serr := os.Stat(out); serr == nil {
			t.Errorf("an error (%v) but a file was written", err)
		}
		return err
	}

	faulty := cleanRuns()
	faulty[2].miscompares = "3"
	if err := run(faulty); err == nil || !strings.Contains(err.Error(), "Equal 0") {
		t.Errorf("a calibration run with miscompares: %v", err)
	}
	if err := run(cleanRuns()[:3]); err == nil || !strings.Contains(err.Error(), "need 5") {
		t.Errorf("three runs: %v", err)
	}
	if err := run(cleanRuns()[:3], "--min-runs", "3"); err != nil {
		t.Errorf("three runs with --min-runs 3: %v", err)
	}
	if err := run(cleanRuns(), "--min-runs", "2"); err == nil {
		t.Error("--min-runs 2 was accepted")
	}
	if err := run(cleanRuns(), "--tolerance", "-1"); err == nil {
		t.Error("a negative tolerance was accepted")
	}
}

func TestCalibrateOnlyAcceptsPredictedOrGenerated(t *testing.T) {
	src, _ := os.ReadFile(calibratePredicted)
	for _, prov := range []string{"measured", "calibrated"} {
		p := filepath.Join(t.TempDir(), "p.yaml")
		body := strings.ReplaceAll(string(src), "provenance: predicted", "provenance: "+prov)
		os.WriteFile(p, []byte(body), 0o644)
		dirs := writeCalibRuns(t, cleanRuns())
		args := []string{"-f", p, "--out", filepath.Join(t.TempDir(), "c.yaml")}
		for _, d := range dirs {
			args = append(args, "--results-dir", d)
		}
		if _, err := runCalibrateCapturing(t, args); err == nil {
			t.Errorf("provenance %s was calibrated", prov)
		}
	}
	// Generated is fine, and a profile with no annotation is not.
	body := strings.ReplaceAll(string(src), "provenance: predicted", "provenance: generated")
	g := filepath.Join(t.TempDir(), "g.yaml")
	os.WriteFile(g, []byte(body), 0o644)
	args := []string{"-f", g, "--out", filepath.Join(t.TempDir(), "c.yaml")}
	for _, d := range writeCalibRuns(t, cleanRuns()) {
		args = append(args, "--results-dir", d)
	}
	fixedClock(t)
	if _, err := runCalibrateCapturing(t, args); err != nil {
		t.Errorf("a generated profile: %v", err)
	}
	var none bytes.Buffer
	for _, l := range strings.Split(string(src), "\n") {
		if !strings.Contains(l, "provenance:") {
			none.WriteString(l + "\n")
		}
	}
	n := filepath.Join(t.TempDir(), "n.yaml")
	os.WriteFile(n, none.Bytes(), 0o644)
	args[1] = n
	args[3] = filepath.Join(t.TempDir(), "c2.yaml")
	if _, err := runCalibrateCapturing(t, args); err == nil {
		t.Error("a profile with no provenance was calibrated")
	}
}

func TestInputsDigestIgnoresOrderAndTracksContent(t *testing.T) {
	dirs := writeCalibRuns(t, cleanRuns())
	set1, err := readEnvelopes(dirs)
	if err != nil {
		t.Fatal(err)
	}
	d1 := set1.Digest
	rev := append([]string(nil), dirs...)
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	if set2, _ := readEnvelopes(rev); d1 != set2.Digest {
		t.Errorf("digest depends on order: %s vs %s", d1, set2.Digest)
	}
	if set3, _ := readEnvelopes(dirs[:4]); d1 == set3.Digest {
		t.Error("digest ignores a dropped run")
	}
	// A single envelope file is a valid input too.
	one := filepath.Join(dirs[0], "envelopes", "001-RunPhaseChanged.json")
	if one, err := readEnvelopes([]string{one}); err != nil || len(one.Envs) != 1 {
		t.Errorf("envelope file: %v", err)
	}
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// A threshold `burnin predict` marked predicted is no longer a prediction once
// the runs replaced its value: left marked, every pass against the calibrated
// floor reports as provisional. A gate no run measured keeps both its
// predicted value and its mark.
func TestCalibrateClearsPredictedMarkOnlyFromMeasuredGates(t *testing.T) {
	fixedClock(t)
	src, _ := os.ReadFile(calibratePredicted)
	body := strings.Replace(string(src), "      value: \"32\"\n", "      value: \"32\"\n      provenance: predicted\n", 1)
	body = strings.Replace(body, "      value: \"225\"\n      applicability: RequiredIfMeasurable\n",
		"      value: \"225\"\n      applicability: RequiredIfMeasurable\n      provenance: predicted\n", 1)
	if strings.Count(body, "      provenance: predicted\n") != 2 {
		t.Fatal("the fixture no longer has the thresholds this test marks")
	}
	p := filepath.Join(t.TempDir(), "p.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "c.yaml")
	args := []string{"-f", p, "--out", out}
	for _, d := range writeCalibRuns(t, cleanRuns()) {
		args = append(args, "--results-dir", d)
	}
	if _, err := runCalibrateCapturing(t, args); err != nil {
		t.Fatal(err)
	}
	s, err := loadSuite([]string{out})
	if err != nil {
		t.Fatal(err)
	}
	th := map[string]api.Threshold{}
	for _, x := range s.Tests["node-memory-bw"].Spec.Thresholds {
		th[x.Metric] = x
	}
	if g := th["hostToDeviceBandwidthGBs"]; g.Value == "32" || g.Provenance != "" {
		t.Errorf("measured gate = %+v, want a calibrated value with no predicted mark", g)
	}
	if g := th["peerReadBandwidthGBs"]; g.Value != "225" || g.Provenance != contract.ProvenancePredicted {
		t.Errorf("unmeasured gate = %+v, want the predicted value and mark kept", g)
	}
}
