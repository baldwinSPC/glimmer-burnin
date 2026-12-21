// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// #370: DCGM's per-plugin statistics files are opt-in. These tests drive run()
// against a stand-in dcgmi that records its argv and, when handed --statspath,
// writes a stats file there the way DCGM does. No GPU, no DCGM.

const fakeStatsPayload = `{"name":"memory","GPU0":{"timing":[{"subtest":"L1","seconds":1.0}]}}` + "\n"

// fakeDcgmi writes a stand-in dcgmi into a temp dir and returns its path and
// the file its argv is appended to, one invocation per line.
func fakeDcgmi(t *testing.T) (bin, argvLog string) {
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
	statsBody := filepath.Join(dir, "stats-body.json")
	if err := os.WriteFile(statsBody, []byte(fakeStatsPayload), 0o644); err != nil {
		t.Fatal(err)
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
  if [ -n "$dir" ]; then cp '` + statsBody + `' "$dir/stats_memory.json"; fi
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
		if strings.HasPrefix(line, "diag ") {
			return line
		}
	}
	t.Fatalf("dcgmi diag was never invoked; argv log:\n%s", b)
	return ""
}

func runWithFakeDcgmi(t *testing.T, stats string) (runner.Result, int, string) {
	t.Helper()
	bin, argvLog := fakeDcgmi(t)
	t.Setenv("BURNIN_DCGM_BIN", bin)
	t.Setenv("BURNIN_DCGM_HOSTENGINE_ADDRESS", "127.0.0.1:5555")
	t.Setenv("BURNIN_DURATION_SECONDS", "60")
	t.Setenv("BURNIN_DCGM_SAMPLE_INTERVAL_SECONDS", "60")
	t.Setenv(envStats, stats)
	stdout, code := captureRun(t)
	return runner.Parse("dcgm-diag", stdout, code), code, diagArgv(t, argvLog)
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
		"stats_cr.json":    "{}\r\n",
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
	for _, name := range []string{"stats_big.json", "stats_cr.json", "stats_fence.json", "stats ok.json", "sub"} {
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
	writeStatsArtifacts(&out, t.TempDir(), nil, true)
	if !strings.Contains(out.String(), "BURNIN_DCGM_HOSTENGINE_ADDRESS") {
		t.Errorf("an external engine with no stats files is not explained:\n%s", out.String())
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
