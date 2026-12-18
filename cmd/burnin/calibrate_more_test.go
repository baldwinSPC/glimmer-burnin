package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

const h100 = "kernel=6.8.0 os=Ubuntu 24.04 arch=amd64 accelerator=nvidia:0x2330"

// writeEnv writes one finished run of one node.
func writeEnv(t *testing.T, root, node, fp, uid string, results ...contract.TestResult) string {
	t.Helper()
	dir := filepath.Join(root, uid)
	env := contract.Envelope{
		Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		DeliveryID:  "d-" + uid,
		Run:         contract.RunRef{Namespace: "local", Name: node, UID: uid},
		Fingerprint: map[string]string{node: fp},
		Results:     results,
	}
	if err := writeJSON(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"), env); err != nil {
		t.Fatal(err)
	}
	return dir
}

func bw(v float64) contract.TestResult {
	return contract.TestResult{Name: "node-memory-bw", Kind: "memory-bw", Phase: "Passed", Metrics: map[string]string{
		"hostToDeviceBandwidthGBs": strconv.FormatFloat(v, 'f', 2, 64),
		"deviceToHostBandwidthGBs": strconv.FormatFloat(v, 'f', 2, 64),
	}}
}

func burn(devices, memGB string) contract.TestResult {
	return contract.TestResult{Name: "node-gpu-burn", Kind: "gpu-burn", Phase: "Passed", Metrics: map[string]string{
		"miscompares": "0", "deviceCount": devices, "gpuTempC": "70", "memoryTotalGB": memGB,
	}}
}

func calibrateArgs(extra []string, dirs []string) []string {
	args := append([]string{}, extra...)
	for _, d := range dirs {
		args = append(args, "--results-dir", d)
	}
	return args
}

// A profile for the pooled and variant tests: gates the memory-bw rows only.
func nodeProfile(t *testing.T) string {
	t.Helper()
	b, _ := os.ReadFile(calibratePredicted)
	body := strings.ReplaceAll(string(b), "value: \"60\"", "value: \"30\"")
	p := filepath.Join(t.TempDir(), "p.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPooledNodesLeaveAnOutlierOutOfTheBand(t *testing.T) {
	fixedClock(t)
	root := t.TempDir()
	var dirs []string
	good := []float64{52.1, 52.4, 51.9, 52.3, 52.2}
	for _, n := range []string{"gpu-01", "gpu-02", "gpu-03"} {
		for i, v := range good {
			dirs = append(dirs, writeEnv(t, root, n, h100, n+"-"+strconv.Itoa(i), bw(v), burn("8", "80")))
		}
	}
	// A fourth node on a degraded link: 30 % down.
	for i, v := range good {
		dirs = append(dirs, writeEnv(t, root, "gpu-04", h100, "gpu-04-"+strconv.Itoa(i), bw(v*0.7), burn("8", "80")))
	}
	out := filepath.Join(t.TempDir(), "c.yaml")
	stdout, err := runCalibrateCapturing(t, calibrateArgs([]string{"-f", nodeProfile(t), "--out", out}, dirs))
	if err != nil {
		t.Fatal(err)
	}
	// The band is the good nodes' alone: p5 51.9 less the 2 % margin.
	if !strings.Contains(stdout, "50.85") {
		t.Errorf("the band was widened by the degraded node:\n%s", stdout)
	}
	if !strings.Contains(stdout, "OUTLIER NODES") || !strings.Contains(stdout, "gpu-04  node-memory-bw/hostToDeviceBandwidthGBs") {
		t.Errorf("the degraded node was not reported:\n%s", stdout)
	}
	doc, _ := os.ReadFile(out)
	if !strings.Contains(string(doc), `\"outlierNodes\":[\"gpu-04\"]`) && !strings.Contains(string(doc), `"outlierNodes":["gpu-04"]`) {
		t.Errorf("the annotation does not name the outlier:\n%s", doc)
	}
	if !strings.Contains(string(doc), `"nodes":4`) || !strings.Contains(string(doc), `"n":20`) {
		t.Errorf("the annotation does not count 4 nodes / 20 runs:\n%s", doc)
	}
}

func TestPoolingNeedsOneModelAndOneConfigurationPerNode(t *testing.T) {
	fixedClock(t)
	root := t.TempDir()
	var dirs []string
	for i := 0; i < 5; i++ {
		dirs = append(dirs, writeEnv(t, root, "gpu-01", h100, "a"+strconv.Itoa(i), bw(52), burn("8", "80")))
		dirs = append(dirs, writeEnv(t, root, "mi-01", "kernel=6.8.0 os=Ubuntu 24.04 arch=amd64 accelerator=amd:0x74a1", "b"+strconv.Itoa(i), bw(60), burn("8", "192")))
	}
	run := func(extra ...string) (string, error) {
		out := filepath.Join(t.TempDir(), "c.yaml")
		return runCalibrateCapturing(t, calibrateArgs(append([]string{"-f", nodeProfile(t), "--out", out}, extra...), dirs))
	}
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "--model") || !strings.Contains(err.Error(), "mi-01") {
		t.Errorf("two models: %v", err)
	}
	if out, err := run("--model", "nvidia:0x2330"); err != nil || strings.Contains(out, "mi-01") {
		t.Errorf("--model: %v\n%s", err, out)
	}
	if _, err := run("--model", "nvidia:0xffff"); err == nil {
		t.Error("a model no node has was accepted")
	}
	// One node whose runs disagree on kernel: refused as baseline promote does.
	d := []string{
		writeEnv(t, t.TempDir(), "gpu-09", h100, "x1", bw(52)),
		writeEnv(t, t.TempDir(), "gpu-09", strings.Replace(h100, "6.8.0", "6.9.0", 1), "x2", bw(52)),
	}
	_, err := runCalibrateCapturing(t, calibrateArgs([]string{"-f", nodeProfile(t), "--out", filepath.Join(t.TempDir(), "d.yaml")}, d))
	if err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Errorf("drifting fingerprint: %v", err)
	}
}

func TestAFaultOnAnyPooledNodeRefusesTheCalibration(t *testing.T) {
	fixedClock(t)
	root := t.TempDir()
	var dirs []string
	for _, n := range []string{"gpu-01", "gpu-02", "gpu-03"} {
		for i := 0; i < 5; i++ {
			b := burn("8", "80")
			if n == "gpu-03" && i == 0 {
				b.Metrics["miscompares"] = "2"
			}
			dirs = append(dirs, writeEnv(t, root, n, h100, n+strconv.Itoa(i), bw(52), b))
		}
	}
	_, err := runCalibrateCapturing(t, calibrateArgs([]string{"-f", nodeProfile(t), "--out", filepath.Join(t.TempDir(), "c.yaml")}, dirs))
	if err == nil || !strings.Contains(err.Error(), "Equal 0") {
		t.Errorf("a fault on one node: %v", err)
	}
}

func gemm(name, axis string, v float64) contract.TestResult {
	return contract.TestResult{Name: name, Kind: "gemm-sweep", Phase: "Passed",
		VariantAxes: map[string]string{"precision": axis},
		Metrics:     map[string]string{"throughputTflops": strconv.FormatFloat(v, 'f', 1, 64)}}
}

func TestVariantCellsAreCalibratedFromTheirOwnResults(t *testing.T) {
	fixedClock(t)
	root := t.TempDir()
	var dirs []string
	for i, v := range []float64{900, 905, 895, 902, 898} {
		dirs = append(dirs, writeEnv(t, root, "gpu-01", h100, "v"+strconv.Itoa(i),
			gemm("gemm-fp8", "fp8", v*2), gemm("gemm-bf16", "bf16", v)))
	}
	out := filepath.Join(t.TempDir(), "c.yaml")
	args := calibrateArgs([]string{"-f", "testdata/calibrate/predicted-variants.yaml", "--out", out}, dirs)
	stdout, err := runCalibrateCapturing(t, args)
	if err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	doc, _ := os.ReadFile(out)
	diff, _, _ := strings.Cut(stdout, "\nwrote ")
	golden(t, "calibrated-variants.golden.yaml", string(doc))
	golden(t, "calibrated-variants.diff.golden.txt", diff+"\n")

	s, err := loadSuite([]string{out})
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := s.buildPlan("", "n1", 0, nil)
	if err != nil {
		t.Fatalf("the calibrated suite does not plan: %v", err)
	}
	got := map[string]string{}
	for _, c := range p.Tests {
		if len(c.Spec.Thresholds) != 1 {
			t.Fatalf("%s has %d thresholds, want its own one", c.Name, len(c.Spec.Thresholds))
		}
		got[c.Name] = c.Spec.Thresholds[0].Value
	}
	// fp8 inherited the parent's 100 and bf16 had its own 2000: both are now
	// the cell's own measurement, about 1790 and 895 less their margins.
	if got["gemm-fp8"] == "100" || got["gemm-bf16"] == "2000" || got["gemm-fp8"] == got["gemm-bf16"] {
		t.Errorf("cell thresholds = %v", got)
	}
	if n := len(s.Tests["gemm"].Spec.Thresholds); n != 0 {
		t.Errorf("the parent kept %d thresholds no cell applies", n)
	}
}

// A fake docker: each run prints a slightly different bandwidth.
const fakeDocker = `#!/bin/sh
state=${STUB_STATE:?}
printf '%s\n' "$*" >>"$state/argv"
if [ "$1" = run ]; then
	n=$(cat "$state/n" 2>/dev/null || echo 0)
	n=$((n + 1))
	echo "$n" >"$state/n"
	echo "hostToDeviceBandwidthGBs=52.$n"
	echo "deviceToHostBandwidthGBs=51.$n"
	exit 0
fi
exit 0
`

const repeatProfile = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: mem
  annotations:
    burnin.glimmer.ai/provenance: predicted
spec:
  kind: memory-bw
  thresholds:
    - metric: hostToDeviceBandwidthGBs
      comparison: GreaterThanOrEqual
      value: "32"
    - metric: deviceToHostBandwidthGBs
      comparison: GreaterThanOrEqual
      value: "32"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: first-contact
  annotations:
    burnin.glimmer.ai/provenance: predicted
spec:
  tests:
    - testRef: mem
`

func installFakeDocker(t *testing.T) string {
	t.Helper()
	bin, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_STATE", state)
	return state
}

func TestRepeatRunsThresholdlessThenCalibrates(t *testing.T) {
	fixedClock(t)
	state := installFakeDocker(t)
	work := filepath.Join(t.TempDir(), "work")
	out := filepath.Join(t.TempDir(), "c.yaml")
	fixtures := filepath.Join(t.TempDir(), "fx")
	report := filepath.Join(t.TempDir(), "report.md")
	stdout, err := runCalibrateCapturing(t, []string{
		"-f", writeSuite(t, repeatProfile), "--repeat", "5", "--work-dir", work, "--node", "gpu-01", "--runtime", "docker",
		"--out", out, "--fixtures-dir", fixtures, "--report", report,
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if b, _ := os.ReadFile(filepath.Join(state, "n")); strings.TrimSpace(string(b)) != "5" {
		t.Errorf("the runtime ran %q times, want 5", b)
	}
	for i := 1; i <= 5; i++ {
		if _, err := os.Stat(filepath.Join(work, "run-0"+strconv.Itoa(i), "envelopes", "001-RunPhaseChanged.json")); err != nil {
			t.Errorf("run %d left no envelope: %v", i, err)
		}
	}
	// The runs were thresholdless.
	tl, _ := os.ReadFile(filepath.Join(work, "thresholdless.yaml"))
	if strings.Contains(string(tl), "thresholds") {
		t.Errorf("the repeat suite still has thresholds:\n%s", tl)
	}
	doc, _ := os.ReadFile(out)
	if !strings.Contains(string(doc), "provenance: calibrated") || !strings.Contains(string(doc), `"n":5`) {
		t.Errorf("output:\n%s", doc)
	}
	if !strings.Contains(stdout, "hostToDeviceBandwidthGBs") {
		t.Errorf("no diff printed:\n%s", stdout)
	}

	// Fixtures: every file listed, and each digest is the file's.
	var m fixtureManifest
	raw, err := os.ReadFile(filepath.Join(fixtures, "MANIFEST.json"))
	envelopes := 0
	if err == nil && json.Unmarshal(raw, &m) == nil {
		for _, f := range m.Files {
			if strings.Contains(f.Path, "/envelopes/") {
				envelopes++
			}
		}
	}
	if err != nil || envelopes != 5 || !strings.HasPrefix(m.InputsDigest, "sha256:") {
		t.Fatalf("manifest = %s, %v", raw, err)
	}
	for _, f := range m.Files {
		b, err := os.ReadFile(filepath.Join(fixtures, f.Path))
		if err != nil || sha256hex(b) != f.SHA256 {
			t.Errorf("%s: %v (digest %s)", f.Path, err, f.SHA256)
		}
	}
	// Fixtures are themselves valid inputs, and give the same digest.
	var fx []string
	for i := 1; i <= 5; i++ {
		fx = append(fx, filepath.Join(fixtures, "run-0"+strconv.Itoa(i)))
	}
	if set, err := readEnvelopes(fx); err != nil || set.Digest != m.InputsDigest {
		t.Errorf("fixtures digest = %v, %v; want %s", set, err, m.InputsDigest)
	}
	if rb, _ := os.ReadFile(report); !strings.Contains(string(rb), "# First-contact calibration report, 2026-12-11") ||
		!strings.Contains(string(rb), "| node-memory-bw") && !strings.Contains(string(rb), "| mem |") {
		t.Errorf("report:\n%s", rb)
	}
	// And a non-empty fixtures dir is refused.
	if _, err := runCalibrateCapturing(t, []string{"-f", writeSuite(t, repeatProfile), "--repeat", "5", "--work-dir", work + "2",
		"--out", out + "2", "--fixtures-dir", fixtures}); err == nil {
		t.Error("a non-empty fixtures directory was accepted")
	}
}

func TestRepeatChecksProvenanceBeforeRunningAnything(t *testing.T) {
	state := installFakeDocker(t)
	body := strings.ReplaceAll(repeatProfile, "provenance: predicted", "provenance: measured")
	_, err := runCalibrateCapturing(t, []string{"-f", writeSuite(t, body), "--repeat", "5", "--work-dir", filepath.Join(t.TempDir(), "w"),
		"--runtime", "docker", "--out", filepath.Join(t.TempDir(), "c.yaml")})
	if err == nil || !strings.Contains(err.Error(), "provenance") {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(filepath.Join(state, "n")); serr == nil {
		t.Error("the runtime was started for a profile that would be refused")
	}
}

func TestRepeatNeedsAWorkDirAndAPositiveCount(t *testing.T) {
	for _, args := range [][]string{
		{"-f", "x.yaml", "--repeat", "3", "--out", "o.yaml"},
		{"-f", "x.yaml", "--repeat", "-1", "--work-dir", "w", "--out", "o.yaml"},
		{"-f", "x.yaml", "--out", "o.yaml"},
		{"-f", "x.yaml", "--results-dir", "r", "--out", "o.yaml", "--catalog-file", "c.go"},
	} {
		if err := runCalibrate(args); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}

func TestCatalogPatchProposesOnlyMeasuredFactsTheEntryLeavesUnknown(t *testing.T) {
	fixedClock(t)
	root := t.TempDir()
	var dirs []string
	for i := 0; i < 5; i++ {
		dirs = append(dirs, writeEnv(t, root, "gpu-01", h100, "c"+strconv.Itoa(i), bw(52), burn("8", "80")))
	}
	dir := t.TempDir()
	cat := filepath.Join(dir, "pkg", "hwcatalog", "entries.go")
	src, _ := os.ReadFile("testdata/calibrate/entries.go.txt")
	if err := writeNew(cat, src); err != nil {
		t.Fatal(err)
	}
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)

	patch := filepath.Join(dir, "catalog.patch")
	abs := func(p string) string { return filepath.Join(old, p) }
	_, err := runCalibrateCapturing(t, calibrateArgs([]string{"-f", abs(calibratePredicted), "--out", filepath.Join(dir, "c.yaml"),
		"--catalog-file", "pkg/hwcatalog/entries.go", "--catalog-patch", patch}, dirs))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(patch)
	// The patch is stable apart from the digest line, which is not under test here.
	goldenAt(t, filepath.Join(old, "testdata", "calibrate", "catalog.golden.patch"), string(got))

	// memoryTotalGB (80) is already stated and is not touched; the unknown
	// default power limit is not measured by these runs; GPUsPerNode is.
	if strings.Contains(string(got), "MemoryGB") || !strings.Contains(string(got), "GPUsPerNode: Fact[int]{Value: 8, Provenance: Measured") {
		t.Errorf("patch:\n%s", got)
	}
	// It applies to the catalog source as written, and nothing is applied for us.
	if after, _ := os.ReadFile(cat); string(after) != string(src) {
		t.Error("the catalog file was modified")
	}
	if _, err := exec.LookPath("git"); err == nil {
		cmd := exec.Command("git", "apply", "--check", "--unsafe-paths", patch)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("git apply --check: %v\n%s", err, out)
		}
	}
	// An entry the catalog does not have is an error, not a guess.
	_, err = runCalibrateCapturing(t, calibrateArgs([]string{"-f", abs(calibratePredicted), "--out", filepath.Join(dir, "d.yaml"),
		"--catalog-file", "pkg/hwcatalog/entries.go", "--catalog-patch", filepath.Join(dir, "d.patch"), "--catalog-key", "10de:ffff"}, dirs))
	if err == nil || !strings.Contains(err.Error(), "no entry") {
		t.Errorf("unknown entry: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(dir, "d.yaml")); serr == nil {
		t.Error("an output was written although the catalog diff was refused")
	}
}

func TestUnifiedInsertionsHunkHeaders(t *testing.T) {
	lines := strings.Split("a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nm\nn\no\np", "\n")
	got := unifiedInsertions("f.go", lines, map[int][]string{2: {"X"}, 12: {"Y", "Z"}})
	want := "--- a/f.go\n+++ b/f.go\n@@ -1,5 +1,6 @@\n a\n b\n+X\n c\n d\n e\n@@ -10,6 +11,8 @@\n j\n k\n l\n+Y\n+Z\n m\n n\n o\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// A fingerprint from before #1133 names the CPU's integrated GPU beside the
// accelerators. The model is the class the tests reported running on, never
// whichever accelerator token came last; with no such report it is refused.
func TestModelIsTheDeviceClassTheTestsRanOn(t *testing.T) {
	fixedClock(t)
	const fp = "kernel=6.8.0-151-generic os=Ubuntu 24.04.5 LTS arch=amd64 accelerator=nvidia:0x2bb5 accelerator=nvidia:0x2bb5 accelerator=nvidia:0x2bb5 accelerator=nvidia:0x2bb5 accelerator=amd:0x13c0"
	named := func(r contract.TestResult, name string) contract.TestResult {
		m := map[string]string{"gpuName": name}
		for k, v := range r.Metrics {
			m[k] = v
		}
		r.Metrics = m
		return r
	}
	write := func(gpuName string) []string {
		root := t.TempDir()
		var dirs []string
		for i := 0; i < 5; i++ {
			rs := []contract.TestResult{bw(43), burn("4", "96")}
			if gpuName != "" {
				rs = []contract.TestResult{named(bw(43), gpuName), named(burn("4", "96"), gpuName)}
			}
			dirs = append(dirs, writeEnv(t, root, "node-b", fp, "r"+strconv.Itoa(i), rs...))
		}
		return dirs
	}
	run := func(dirs []string, extra ...string) (string, string, error) {
		out := filepath.Join(t.TempDir(), "c.yaml")
		stdout, err := runCalibrateCapturing(t, calibrateArgs(append([]string{"-f", nodeProfile(t), "--out", out}, extra...), dirs))
		b, _ := os.ReadFile(out)
		return stdout, string(b), err
	}

	nv := write("NVIDIA RTX PRO 6000 Blackwell Server Edition")
	stdout, doc, err := run(nv)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc, `"model":"nvidia:0x2bb5"`) || strings.Contains(doc, "13c0") {
		t.Errorf("annotation does not record nvidia:0x2bb5:\n%s", doc)
	}
	if !strings.Contains(stdout, "note: node node-b: the fingerprint names nvidia:0x2bb5, amd:0x13c0") {
		t.Errorf("no note that the fingerprint named two classes:\n%s", stdout)
	}
	// --model cannot pick the class the tests did not run on.
	if _, _, err := run(nv, "--model", "amd:0x13c0"); err == nil {
		t.Error("--model amd:0x13c0 was accepted for runs on NVIDIA devices")
	}

	// No device name reported: ambiguous, so refused unless --model picks.
	bare := write("")
	if _, _, err := run(bare); err == nil || !strings.Contains(err.Error(), "--model") || !strings.Contains(err.Error(), "amd:0x13c0") {
		t.Errorf("ambiguous classes: %v", err)
	}
	if _, doc, err := run(bare, "--model", "nvidia:0x2bb5"); err != nil || !strings.Contains(doc, `"model":"nvidia:0x2bb5"`) {
		t.Errorf("--model nvidia:0x2bb5: %v\n%s", err, doc)
	}
	if _, _, err := run(bare, "--model", "nvidia:0xffff"); err == nil {
		t.Error("a model the fingerprint does not name was accepted")
	}
}

// Two entries, each a sweep: the cells --shuffle has to interleave.
const shuffleProfileSuite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: mem
  annotations:
    burnin.glimmer.ai/provenance: predicted
spec:
  kind: memory-bw
  thresholds:
    - metric: hostToDeviceBandwidthGBs
      comparison: GreaterThanOrEqual
      value: "32"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: mem2
  annotations:
    burnin.glimmer.ai/provenance: predicted
spec:
  kind: memory-bw
  thresholds:
    - metric: deviceToHostBandwidthGBs
      comparison: GreaterThanOrEqual
      value: "32"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: first-contact
  annotations:
    burnin.glimmer.ai/provenance: predicted
spec:
  tests:
    - testRef: mem
      variants:
        - name: a
        - name: b
        - name: c
    - testRef: mem2
      variants:
        - name: p
        - name: q
`

// recordSettles replaces the settle wait with a record of when it was asked
// for, counted in container runs so far.
func recordSettles(t *testing.T, state string) *[]string {
	t.Helper()
	var calls []string
	old := calibrateSleep
	calibrateSleep = func(d time.Duration) {
		n, _ := os.ReadFile(filepath.Join(state, "n"))
		calls = append(calls, d.String()+" after "+strings.TrimSpace(string(n))+" container run(s)")
	}
	t.Cleanup(func() { calibrateSleep = old })
	return &calls
}

// shuffledOrders runs calibrate --repeat 5 --shuffle seed and returns each
// run's order.txt cells, checking each matches the suite that run was given.
func shuffledOrders(t *testing.T, seed string) [][]string {
	t.Helper()
	state := installFakeDocker(t)
	settles := recordSettles(t, state)
	work := filepath.Join(t.TempDir(), "work")
	stdout, err := runCalibrateCapturing(t, []string{
		"-f", writeSuite(t, shuffleProfileSuite), "--repeat", "5", "--work-dir", work, "--node", "gpu-01", "--runtime", "docker",
		"--shuffle", seed, "--out", filepath.Join(t.TempDir(), "c.yaml"),
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if len(*settles) != 0 {
		t.Errorf("waited with no --settle-seconds: %v", *settles)
	}
	want := []string{"mem-a", "mem-b", "mem-c", "mem2-p", "mem2-q"}
	var orders [][]string
	for i := 1; i <= 5; i++ {
		dir := filepath.Join(work, "run-0"+strconv.Itoa(i))
		raw, err := os.ReadFile(filepath.Join(dir, "order.txt"))
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if !strings.Contains(lines[0], "--shuffle "+seed) || !strings.Contains(lines[0], "run "+strconv.Itoa(i)+" of 5") {
			t.Errorf("run %d: order.txt does not record the seed and run: %q", i, lines[0])
		}
		cells := lines[1:]
		s, err := loadSuite([]string{filepath.Join(dir, "thresholdless.yaml")})
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if tl, _ := os.ReadFile(filepath.Join(dir, "thresholdless.yaml")); strings.Contains(string(tl), "thresholds") {
			t.Errorf("run %d's suite still has thresholds:\n%s", i, tl)
		}
		ran, err := cellOrder(s, "first-contact")
		if err != nil || strings.Join(ran, ",") != strings.Join(cells, ",") {
			t.Errorf("run %d: order.txt says %v, its suite runs %v (%v)", i, cells, ran, err)
		}
		sorted := append([]string(nil), cells...)
		sort.Strings(sorted)
		if strings.Join(sorted, ",") != strings.Join(want, ",") {
			t.Errorf("run %d ran %v, want a permutation of %v", i, cells, want)
		}
		orders = append(orders, cells)
	}
	if _, err := os.Stat(filepath.Join(work, "thresholdless.yaml")); err == nil {
		t.Error("a shared, unshuffled suite was written beside the shuffled ones")
	}
	return orders
}

func TestRepeatShuffleGivesEachRunItsOwnRecordedOrder(t *testing.T) {
	fixedClock(t)
	first := shuffledOrders(t, "42")
	distinct := map[string]bool{}
	for _, o := range first {
		distinct[strings.Join(o, ",")] = true
	}
	if len(distinct) < 2 {
		t.Errorf("every run had the same order: %v", first)
	}
	// The same seed gives the same orders again.
	again := shuffledOrders(t, "42")
	for i := range first {
		if strings.Join(first[i], ",") != strings.Join(again[i], ",") {
			t.Errorf("run %d: seed 42 gave %v, then %v", i+1, first[i], again[i])
		}
	}
}

func TestShuffleKeepsAStageTogether(t *testing.T) {
	s, err := loadSuite([]string{writeSuite(t, strings.Replace(strings.Replace(shuffleProfileSuite,
		"    - testRef: mem\n", "    - testRef: mem\n      stage: both\n", 1),
		"    - testRef: mem2\n", "    - testRef: mem2\n      stage: both\n", 1))})
	if err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 20; run++ {
		p, _ := s.profile("first-contact")
		p = p.DeepCopy()
		shuffleProfile(p, 7, run)
		if p.Spec.Tests[0].TestRef != "mem" || p.Spec.Tests[1].TestRef != "mem2" {
			t.Fatalf("run %d split or reordered a stage: %s, %s", run, p.Spec.Tests[0].TestRef, p.Spec.Tests[1].TestRef)
		}
	}
}

func TestRepeatShuffleRefusesAnInlineEntry(t *testing.T) {
	state := installFakeDocker(t)
	body := strings.Replace(shuffleProfileSuite, "    - testRef: mem2\n", "    - inline: {kind: memory-bw}\n    - testRef: mem2\n", 1)
	_, err := runCalibrateCapturing(t, []string{"-f", writeSuite(t, body), "--repeat", "5", "--work-dir", filepath.Join(t.TempDir(), "w"),
		"--runtime", "docker", "--shuffle", "42", "--out", filepath.Join(t.TempDir(), "c.yaml")})
	if err == nil || !strings.Contains(err.Error(), "inline") {
		t.Fatalf("err = %v", err)
	}
	if _, serr := os.Stat(filepath.Join(state, "n")); serr == nil {
		t.Error("the runtime was started for a profile that would be refused")
	}
}

func TestRepeatSettlesBetweenRunsOnly(t *testing.T) {
	fixedClock(t)
	state := installFakeDocker(t)
	settles := recordSettles(t, state)
	stdout, err := runCalibrateCapturing(t, []string{
		"-f", writeSuite(t, repeatProfile), "--repeat", "5", "--work-dir", filepath.Join(t.TempDir(), "work"), "--runtime", "docker",
		"--settle-seconds", "90", "--out", filepath.Join(t.TempDir(), "c.yaml"),
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	want := []string{
		"1m30s after 1 container run(s)", "1m30s after 2 container run(s)",
		"1m30s after 3 container run(s)", "1m30s after 4 container run(s)",
	}
	if strings.Join(*settles, "; ") != strings.Join(want, "; ") {
		t.Errorf("settles = %v, want %v", *settles, want)
	}
}

func TestShuffleAndSettleFlagsAreValidated(t *testing.T) {
	for _, args := range [][]string{
		{"-f", "x.yaml", "--repeat", "5", "--work-dir", "w", "--out", "o.yaml", "--shuffle", "-1"},
		{"-f", "x.yaml", "--repeat", "5", "--work-dir", "w", "--out", "o.yaml", "--settle-seconds", "-1"},
		{"-f", "x.yaml", "--results-dir", "r", "--out", "o.yaml", "--shuffle", "42"},
		{"-f", "x.yaml", "--results-dir", "r", "--out", "o.yaml", "--settle-seconds", "60"},
	} {
		if err := runCalibrate(args); exitCodeOf(err) != exitError {
			t.Errorf("%v: err = %v, want a usage error (exit %d)", args, err, exitError)
		}
	}
}
