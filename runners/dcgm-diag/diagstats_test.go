// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/baldwinSPC/glimmer-burnin/internal/controller"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// #370: DCGM's per-plugin statistics files are opt-in. These tests drive run()
// against a stand-in dcgmi that records its argv and, when handed --statspath,
// writes a stats file there the way DCGM does. No GPU, no DCGM.

const fakeStatsPayload = `{"name":"memory","GPU0":{"timing":[{"subtest":"L1","seconds":1.0}]}}` + "\n"

// fakeDcgmi writes a stand-in dcgmi into a temp dir and returns its path and
// the file its argv is appended to, one invocation per line. Handed
// --statspath, it copies every file in statsSrc there; nil statsSrc means one
// stats_memory.json holding fakeStatsPayload.
func fakeDcgmi(t *testing.T, statsSrc map[string]string) (bin, argvLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in dcgmi is a shell script")
	}
	dir := t.TempDir()
	argvLog = filepath.Join(dir, "argv.log")
	doc, err := filepath.Abs(filepath.Join("testdata", "gb10-level1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if statsSrc == nil {
		statsSrc = map[string]string{"stats_memory.json": fakeStatsPayload}
	}
	statsDir := filepath.Join(dir, "stats-src")
	if err := os.Mkdir(statsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range statsSrc {
		if err := os.WriteFile(filepath.Join(statsDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
echo "$*" >> '` + argvLog + `'
case "$1" in
discovery) echo "1 GPU found." ;;
diag)
  dir=""
  while [ $# -gt 0 ]; do
    if [ "$1" = "--statspath" ]; then dir="$2"; fi
    shift
  done
  if [ -n "$dir" ]; then cp '` + statsDir + `'/* "$dir/"; fi
  cat '` + doc + `'
  ;;
esac
exit 0
`
	bin = filepath.Join(dir, "dcgmi")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argvLog
}

func diagArgv(t *testing.T, argvLog string) string {
	t.Helper()
	b, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatalf("reading the stand-in's argv log: %v", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		// "diag --help" is the stats-flag probe (statsFlagFor), not the run.
		if strings.HasPrefix(line, "diag ") && line != "diag --help" {
			return line
		}
	}
	t.Fatalf("dcgmi diag was never invoked; argv log:\n%s", b)
	return ""
}

// runWithFakeDcgmi runs the runner against the stand-in dcgmi and a stand-in
// host engine the runner starts itself, which is what --statspath needs.
func runWithFakeDcgmi(t *testing.T, stats string) (runner.Result, int, string) {
	t.Helper()
	stdout, code, argv := runStdoutWithFakeDcgmi(t, stats, false, nil)
	return runner.Parse("dcgm-diag", stdout, code), code, argv
}

// runStdoutWithFakeDcgmi is runWithFakeDcgmi returning the raw stdout.
// external points the runner at an already-running host engine instead.
func runStdoutWithFakeDcgmi(t *testing.T, stats string, external bool, statsSrc map[string]string) (string, int, string) {
	t.Helper()
	bin, argvLog := fakeDcgmi(t, statsSrc)
	t.Setenv("BURNIN_DCGM_BIN", bin)
	if external {
		t.Setenv("BURNIN_DCGM_HOSTENGINE_ADDRESS", "127.0.0.1:5555")
	} else {
		engine := filepath.Join(t.TempDir(), "nv-hostengine")
		if err := os.WriteFile(engine, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("BURNIN_DCGM_HOSTENGINE_ADDRESS", "")
		t.Setenv("BURNIN_NV_HOSTENGINE_BIN", engine)
	}
	t.Setenv("BURNIN_DURATION_SECONDS", "60")
	t.Setenv("BURNIN_DCGM_SAMPLE_INTERVAL_SECONDS", "60")
	t.Setenv(envStats, stats)
	stdout, code := captureRun(t)
	return stdout, code, diagArgv(t, argvLog)
}

func artifactNamed(res runner.Result, name string) (runner.Artifact, bool) {
	for _, a := range res.Artifacts {
		if a.Name == name {
			return a, true
		}
	}
	return runner.Artifact{}, false
}

// Opted in: dcgmi gets --statspath, and what DCGM wrote there comes back as an
// artifact byte for byte, with an index that records its digest.
func TestStatsOptInPassesStatspathAndKeepsTheFiles(t *testing.T) {
	res, _, argv := runWithFakeDcgmi(t, "1")

	if !strings.Contains(argv, " --statspath ") {
		t.Fatalf("dcgmi diag argv %q has no --statspath with %s=1", argv, envStats)
	}
	a, ok := artifactNamed(res, statsArtifactPrefix+"stats_memory.json")
	if !ok {
		t.Fatalf("no stats artifact; artifacts: %+v", res.Artifacts)
	}
	if a.Dropped != "" {
		t.Fatalf("stats artifact dropped by the parser: %s", a.Dropped)
	}
	if a.Payload != fakeStatsPayload {
		t.Errorf("stats payload = %q, want the file DCGM wrote, %q", a.Payload, fakeStatsPayload)
	}
	if a.MediaType != "application/json" {
		t.Errorf("media type = %q, want application/json", a.MediaType)
	}

	ia, ok := artifactNamed(res, statsIndexArtifact)
	if !ok {
		t.Fatalf("no %s artifact", statsIndexArtifact)
	}
	var idx statsIndex
	if err := json.Unmarshal([]byte(ia.Payload), &idx); err != nil {
		t.Fatalf("index does not parse: %v\n%s", err, ia.Payload)
	}
	sum := sha256.Sum256([]byte(fakeStatsPayload))
	if len(idx.Files) != 1 || idx.Files[0].File != "stats_memory.json" ||
		idx.Files[0].SHA256 != hex.EncodeToString(sum[:]) ||
		idx.Files[0].Artifact != statsArtifactPrefix+"stats_memory.json" {
		t.Errorf("index = %+v, want one kept stats_memory.json with its sha256", idx)
	}
	if idx.StatsPath == "" || !strings.Contains(argv, "--statspath "+idx.StatsPath) {
		t.Errorf("index statspath %q is not the one dcgmi was given (%q)", idx.StatsPath, argv)
	}
	// The scratch directory is the runner's own and does not outlive it.
	if _, err := os.Stat(idx.StatsPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stats scratch directory %q still exists after the run (%v)", idx.StatsPath, err)
	}
}

// Off by default: the command line and the output are what they always were.
func TestStatsAreOffByDefault(t *testing.T) {
	for _, v := range []string{"", "0"} {
		res, _, argv := runWithFakeDcgmi(t, v)
		if strings.Contains(argv, "--statspath") {
			t.Errorf("%s=%q: dcgmi diag argv %q carries --statspath", envStats, v, argv)
		}
		if len(res.Artifacts) != 0 {
			t.Errorf("%s=%q: emitted artifacts %+v", envStats, v, res.Artifacts)
		}
	}
}

// Evidence, never a verdict: asking for the stats changes nothing the run
// decides.
func TestStatsDoNotChangeTheVerdict(t *testing.T) {
	off, offCode, _ := runWithFakeDcgmi(t, "")
	on, onCode, _ := runWithFakeDcgmi(t, "1")
	if offCode != onCode {
		t.Errorf("exit with stats = %d, without = %d", onCode, offCode)
	}
	if off.Message != on.Message {
		t.Errorf("message with stats = %q, without = %q", on.Message, off.Message)
	}
}

// A mistyped setting is refused before anything runs, like every other one.
func TestParseStatsEnv(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "1": true, " 1 ": true} {
		got, err := parseStatsEnv(v)
		if err != nil || got != want {
			t.Errorf("parseStatsEnv(%q) = %v, %v; want %v", v, got, err, want)
		}
	}
	for _, v := range []string{"true", "yes", "2", "on"} {
		if _, err := parseStatsEnv(v); err == nil {
			t.Errorf("parseStatsEnv(%q) accepted a value that is neither 0 nor 1", v)
		}
	}
	t.Setenv(envStats, "true")
	if _, err := loadConfig(); err == nil {
		t.Errorf("loadConfig accepted %s=true", envStats)
	}
}

func TestDiagArgsCarryStatspathOnlyWhenSet(t *testing.T) {
	args := diagArgs(config{address: "h:1", statsPath: "/tmp/s1"}, runSpec{arg: "2"}, 0)
	want := []string{"diag", "--host", "h:1", "-r", "2", "-j", "--statspath", "/tmp/s1"}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("args = %q, want %q", args, want)
	}
}

// A file the channel cannot carry is not silently lost: the index names it,
// with its size and digest, and says why.
func TestStatsIndexRecordsWhatItCouldNotKeep(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("x", maxStatsArtifactBytes+1)
	files := map[string]string{
		"stats_big.json":   big,
		"stats_cr.txt":     "a\r\n",
		"stats_fence.json": artifactEndLine + "\n",
		"stats ok.json":    "{}\n",
		"stats_ok.log":     "plain",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	writeStatsArtifacts(&out, dir, nil, false)
	res := runner.Parse("dcgm-diag", out.String()+markerPass+"\n", 0)

	ia, ok := artifactNamed(res, statsIndexArtifact)
	if !ok || ia.Dropped != "" {
		t.Fatalf("index missing or dropped: %+v", res.Artifacts)
	}
	var idx statsIndex
	if err := json.Unmarshal([]byte(ia.Payload), &idx); err != nil {
		t.Fatal(err)
	}
	byName := map[string]statsFile{}
	for _, f := range idx.Files {
		byName[f.File] = f
	}
	for _, name := range []string{"stats_big.json", "stats_cr.txt", "stats_fence.json", "stats ok.json", "sub"} {
		f, ok := byName[name]
		if !ok || f.Omitted == "" || f.Artifact != "" {
			t.Errorf("%s: index entry %+v, want it recorded as omitted with a reason", name, f)
		}
	}
	if f := byName["stats_big.json"]; f.SizeBytes != int64(len(big)) || f.SHA256 == "" {
		t.Errorf("oversized file recorded as %+v, want its true size and digest", f)
	}
	// A payload without a final newline is kept; the channel adds one.
	a, ok := artifactNamed(res, statsArtifactPrefix+"stats_ok.log")
	if !ok || a.Dropped != "" || a.Payload != "plain\n" || a.MediaType != "text/plain" {
		t.Errorf("stats_ok.log artifact = %+v, want kept as text/plain", a)
	}
	for _, a := range res.Artifacts {
		if a.Dropped != "" {
			t.Errorf("the parser dropped %q (%s): the runner emitted something it should have refused", a.Name, a.Dropped)
		}
	}
	if res.ExitCode != 0 || len(res.InvalidNames) > 0 {
		t.Errorf("payload leaked into the metric stream: %+v", res)
	}
}

// Asked for and not obtained must still say so.
func TestStatsIndexExplainsAnEmptyResult(t *testing.T) {
	var out bytes.Buffer
	writeStatsArtifacts(&out, t.TempDir(), nil, false)
	if !strings.Contains(out.String(), "DCGM wrote no stats files") {
		t.Errorf("an empty stats directory is not explained:\n%s", out.String())
	}

	out.Reset()
	writeStatsArtifacts(&out, "", errors.New("read-only file system"), false)
	if !strings.Contains(out.String(), "read-only file system") || !strings.Contains(out.String(), statsIndexArtifact) {
		t.Errorf("a stats directory that could not be created is not recorded:\n%s", out.String())
	}
}

// The runner cannot import pkg/runner (its image builds from this directory
// alone), so its copy of the cap is held to the parser's here.
func TestStatsCapIsTheParsersCap(t *testing.T) {
	if maxStatsArtifactBytes != runner.MaxArtifactBytes {
		t.Errorf("maxStatsArtifactBytes = %d, pkg/runner.MaxArtifactBytes = %d",
			maxStatsArtifactBytes, runner.MaxArtifactBytes)
	}
}

// #1268: DCGM checks --statspath on the host engine's side, so a directory in
// this container means nothing to an external engine. The flag is not passed,
// and the index says why.
func TestStatsAreNotPassedToAnExternalEngine(t *testing.T) {
	stdout, code, argv := runStdoutWithFakeDcgmi(t, "1", true, nil)
	if strings.Contains(argv, "--statspath") {
		t.Fatalf("dcgmi diag argv %q carries --statspath to an external host engine", argv)
	}
	res := runner.Parse("dcgm-diag", stdout, code)
	ia, ok := artifactNamed(res, statsIndexArtifact)
	if !ok || ia.Dropped != "" {
		t.Fatalf("no index for stats that were asked for: %+v", res.Artifacts)
	}
	var idx statsIndex
	if err := json.Unmarshal([]byte(ia.Payload), &idx); err != nil {
		t.Fatal(err)
	}
	if idx.StatsPath != "" || len(idx.Files) != 0 ||
		!strings.Contains(idx.Note, "BURNIN_DCGM_HOSTENGINE_ADDRESS") ||
		!strings.Contains(idx.Note, "--statspath was not passed") {
		t.Errorf("index = %+v, want no statspath, no files and the external engine as the reason", idx)
	}
}

// prettyStats is a stats file the way DCGM writes one: indented, about four
// lines per sample.
func prettyStats(t *testing.T, plugin string, samples int) string {
	t.Helper()
	type sample struct {
		Timestamp int64   `json:"timestamp"`
		Value     float64 `json:"value"`
	}
	doc := struct {
		Name    string   `json:"name"`
		Samples []sample `json:"samples"`
	}{Name: plugin}
	for i := 0; i < samples; i++ {
		doc.Samples = append(doc.Samples, sample{Timestamp: 1700000000000000 + int64(i)*1000000, Value: float64(i) + 0.25})
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// tailOpener serves log the way the kubelet does for ReadRunnerLogs: a line
// tail, or a byte-limited head.
func tailOpener(log string) controller.LogOpener {
	return func(_ context.Context, o *corev1.PodLogOptions) (io.ReadCloser, error) {
		text := log
		if o.TailLines != nil {
			lines := strings.SplitAfter(strings.TrimSuffix(text, "\n"), "\n")
			if n := int(*o.TailLines); len(lines) > n {
				lines = lines[len(lines)-n:]
			}
			text = strings.Join(lines, "") + "\n"
		}
		if o.LimitBytes != nil && int64(len(text)) > *o.LimitBytes {
			text = text[:*o.LimitBytes]
		}
		return io.NopCloser(strings.NewReader(text)), nil
	}
}

// #1268: the operator reads the end of the log only. A stats set longer than
// that window, read the way the operator reads it, must never leave the index
// naming as kept a file the read lost.
func TestStatsIndexNeverNamesAFileTheOperatorsReadLost(t *testing.T) {
	src := map[string]string{
		// Pretty-printed, these alone are several times the 2000-line window.
		"stats_memory.json":         prettyStats(t, "memory", 1000),
		"stats_pcie.json":           prettyStats(t, "pcie", 1000),
		"stats_targeted_power.json": prettyStats(t, "targeted_power", 1000),
	}
	// And these, even compacted, are more bytes than the operator keeps.
	for _, p := range []string{"stats_a.json", "stats_b.json", "stats_c.json", "stats_d.json", "stats_e.json"} {
		src[p] = prettyStats(t, p, 4000)
	}
	stdout, code, _ := runStdoutWithFakeDcgmi(t, "1", false, src)
	// Whatever the runner logged before the stats is older than them.
	log := strings.Repeat("sampler: reading GPU fields\n", 3000) + stdout

	text, err := controller.ReadRunnerLogs(context.Background(), tailOpener(log))
	if err != nil && !errors.Is(err, controller.ErrLogTruncated) {
		t.Fatal(err)
	}
	res := runner.Parse("dcgm-diag", text, code)
	if full := runner.Parse("dcgm-diag", stdout, code); res.Verdict != full.Verdict || res.Message != full.Message {
		t.Errorf("verdict through the operator's read = %v %q, from the whole log = %v %q",
			res.Verdict, res.Message, full.Verdict, full.Message)
	}
	ia, ok := artifactNamed(res, statsIndexArtifact)
	if !ok || ia.Dropped != "" {
		t.Fatalf("the index did not survive the operator's read: %+v", res.Artifacts)
	}
	var idx statsIndex
	if err := json.Unmarshal([]byte(ia.Payload), &idx); err != nil {
		t.Fatal(err)
	}
	if len(idx.Files) != len(src) {
		t.Fatalf("index lists %d files, DCGM wrote %d", len(idx.Files), len(src))
	}
	kept, omitted := 0, 0
	for _, f := range idx.Files {
		if f.Artifact == "" {
			if f.Omitted == "" {
				t.Errorf("%s is neither kept nor omitted with a reason", f.File)
			}
			omitted++
			continue
		}
		kept++
		a, ok := artifactNamed(res, f.Artifact)
		if !ok || a.Dropped != "" {
			t.Errorf("the index names %s as kept in %s, which the operator's read lost (%+v)", f.File, f.Artifact, a)
			continue
		}
		var want bytes.Buffer
		if err := json.Compact(&want, []byte(src[f.File])); err != nil {
			t.Fatal(err)
		}
		if a.Payload != want.String()+"\n" || !f.Compacted {
			t.Errorf("%s: artifact is not the compacted file (compacted=%v, %d bytes)", f.File, f.Compacted, len(a.Payload))
		}
		sum := sha256.Sum256([]byte(src[f.File]))
		if f.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: index sha256 is not of the file as DCGM wrote it", f.File)
		}
	}
	if kept == 0 || omitted == 0 {
		t.Errorf("kept %d, omitted %d: the test is meant to exercise both", kept, omitted)
	}
}

// The runner's share of the log is held under the operator's window, with
// room left for the index, the metrics and the verdict after it.
func TestStatsLogBudgetIsWithinTheOperatorsWindow(t *testing.T) {
	if 2*statsLogLines > controller.LogTailLines || 2*statsLogBytes > controller.LogMaxBytes {
		t.Errorf("stats budget %d lines / %d bytes is more than half the operator's window, %d lines / %d bytes",
			statsLogLines, statsLogBytes, controller.LogTailLines, controller.LogMaxBytes)
	}
}
