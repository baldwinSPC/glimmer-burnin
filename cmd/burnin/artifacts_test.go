// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

const soakStdout = `sustainedThroughputTflops=812.5
-----BEGIN BURNIN ARTIFACT devlog.ndjson application/x-ndjson-----
{"schema":1,"kind":"devlog","devices":[{"device":0,"bucketS":1.000,"buckets":1}],"events":0,"eventsDropped":0}
{"type":"bucket","device":0,"t":"2026-12-11T00:00:00.000Z","tEnd":"2026-12-11T00:00:00.750Z","n":4,"tempC":[60.0,60.5,61.0]}
-----END BURNIN ARTIFACT-----
-----BEGIN BURNIN ARTIFACT ../escape.txt text/plain-----
nope
-----END BURNIN ARTIFACT-----
samples_taken=4
`

// THE GAP THIS CLOSES: pkg/runner extracted a soak's fenced evidence and
// `burnin run` threw it away, so a bare-metal soak left no per-device record
// at all. Each attempt's artifacts now land in the results directory, byte for
// byte, under the seal.
func TestBurninRunFilesEachAttemptsArtifactsUnderTheSeal(t *testing.T) {
	dir := t.TempDir()
	hook := artifactHook(dir, nil)
	res := runner.Parse("thermal-soak", soakStdout, 0)
	hook("thermal-soak", 1, res)
	hook("thermal-soak", 2, res) // a repeat never overwrites the attempt before it

	if err := writeResults(dir, sampleReport(), nil,
		localrun.Plan{Tests: []localrun.PlannedTest{{Name: "compute-smoke", Required: true}}}); err != nil {
		t.Fatalf("writeResults: %v", err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatalf("sealDir: %v", err)
	}
	if problems := mustVerify(t, dir); len(problems) != 0 {
		t.Fatalf("the sealed directory does not verify: %v", problems)
	}

	var want string
	for _, a := range res.Artifacts {
		if a.Name == "devlog.ndjson" {
			want = a.Payload
		}
	}
	for _, attempt := range []string{"attempt-1", "attempt-2"} {
		got, err := os.ReadFile(filepath.Join(dir, "artifacts", "thermal-soak", attempt, "devlog.ndjson"))
		if err != nil {
			t.Fatalf("%s: %v", attempt, err)
		}
		if string(got) != want {
			t.Errorf("%s: payload not byte-identical:\n%q\n%q", attempt, got, want)
		}
	}

	raw, err := os.ReadFile(filepath.Join(dir, "artifacts", "thermal-soak", "attempt-1", "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index []artifactIndexEntry
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index) != 2 {
		t.Fatalf("index %+v", index)
	}
	if index[0].File != "devlog.ndjson" || !strings.HasPrefix(index[0].Digest, "sha256:") {
		t.Errorf("kept artifact recorded as %+v", index[0])
	}
	// A name that would leave the directory is RECORDED as refused, not
	// silently skipped and not written anywhere.
	if index[1].Dropped == "" || index[1].File != "" {
		t.Errorf("unsafe name recorded as %+v", index[1])
	}
	if _, err := os.Stat(filepath.Join(dir, "artifacts", "thermal-soak", "escape.txt")); err == nil {
		t.Error("an artifact name escaped its attempt directory")
	}
}

func TestAnAttemptWithNoArtifactsWritesNothing(t *testing.T) {
	dir := t.TempDir()
	artifactHook(dir, nil)("compute-smoke", 1, runner.Parse("compute-smoke", "throughput_tflops=12\n", 0))
	if _, err := os.Stat(filepath.Join(dir, "artifacts")); !os.IsNotExist(err) {
		t.Errorf("an attempt that fenced nothing created artifacts/: %v", err)
	}
}

func TestAnUnsafeTestNameIsRefusedNotRewritten(t *testing.T) {
	dir := t.TempDir()
	_, err := writeAttemptArtifacts(dir, "../up", 1, runner.Parse("thermal-soak", soakStdout, 0).Artifacts)
	if err == nil {
		t.Fatal("a test name with a path separator was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "up")); err == nil {
		t.Fatal("wrote outside the artifacts directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "artifacts")); !os.IsNotExist(err) {
		t.Errorf("a refused test name still created artifacts/: %v", err)
	}
}

// soakTelemetryStdout is a thermal-soak log whose one device's clock slides
// 3 % over 200 post-warm-up samples.
func soakTelemetryStdout() string {
	var b strings.Builder
	b.WriteString("samples_taken=200\n")
	b.WriteString("-----BEGIN BURNIN ARTIFACT telemetry.jsonl application/x-ndjson-----\n")
	b.WriteString("{\"sampleIntervalS\": 0.250, \"devices\": 1, \"linesPerDeviceMax\": 1599}\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "{\"device\": 0, \"t\": %.2f, \"warmup\": false, \"smMHz\": %.0f}\n",
			float64(i)/4, 2400-0.36*float64(i))
	}
	b.WriteString("-----END BURNIN ARTIFACT-----\n")
	return b.String()
}

// fileSoakTelemetry files one attempt of a thermal-soak test the way burnin run
// does (through the OnAttempt hook) and returns the filed telemetry's path and
// the payload the runner fenced.
func fileSoakTelemetry(t *testing.T, dir, test string, attempt int32) (path, payload string) {
	t.Helper()
	res := runner.Parse("thermal-soak", soakTelemetryStdout(), 0)
	if len(res.Artifacts) != 1 || res.Artifacts[0].Name != "telemetry.jsonl" {
		t.Fatalf("parsed artifacts %+v", res.Artifacts)
	}
	artifactHook(dir, nil)(test, attempt, res)
	return filepath.Join(dir, "artifacts", test, fmt.Sprintf("attempt-%d", attempt), "telemetry.jsonl"), res.Artifacts[0].Payload
}

// THE GAP THIS CLOSES for drift: a bare-metal soak's telemetry.jsonl now
// reaches the results directory, so `burnin compare --drift` can read it from
// there, keyed by the test and attempt rather than the file's name (every soak's
// artifact is called telemetry.jsonl).
func TestAFiledTelemetryArtifactIsSealedAndFeedsDrift(t *testing.T) {
	dir := t.TempDir()
	tel, payload := fileSoakTelemetry(t, dir, "soak", 1)
	if err := writeResults(dir, sampleReport(), nil,
		localrun.Plan{Tests: []localrun.PlannedTest{{Name: "compute-smoke", Required: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(tel)
	if err != nil {
		t.Fatalf("the telemetry artifact was not filed: %v", err)
	}
	if string(body) != payload {
		t.Errorf("filed telemetry is not byte-identical to the fenced payload")
	}

	// Sealed like everything else the run wrote, and an edit is caught.
	if problems := mustVerify(t, dir); len(problems) != 0 {
		t.Fatalf("verify: %v", problems)
	}
	sums, err := os.ReadFile(filepath.Join(dir, sumsFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"artifacts/soak/attempt-1/telemetry.jsonl", "artifacts/soak/attempt-1/index.json"} {
		if !strings.Contains(string(sums), "  "+rel+"\n") {
			t.Errorf("SHA256SUMS does not cover %s:\n%s", rel, sums)
		}
	}

	// compare --drift reads it from there, keyed by the test and attempt.
	series, err := driftSeries(nil, []string{tel})
	if err != nil || len(series) != 1 || series[0].Key != "soak/attempt-1/smMHz[device=0]" {
		t.Fatalf("drift series %+v (%v)", series, err)
	}
	if err := runCompare([]string{"--drift", "--telemetry", tel}); err != nil {
		t.Errorf("--drift --telemetry on a filed artifact: %v", err)
	}

	if err := os.WriteFile(tel, append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if problems := mustVerify(t, dir); len(problems) == 0 {
		t.Error("an edited artifact verified clean")
	}
}

// The attestation signs SHA256SUMS's digest, so a filed artifact is covered by
// the signature through the seal: an edit after signing fails attest verify.
func TestASignedRunsAttestationCoversItsArtifacts(t *testing.T) {
	keyPath, _, pub := testKeys(t)
	signer, err := attest.LoadSigner(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tel, _ := fileSoakTelemetry(t, dir, "soak", 1)
	fileResults(dir, sampleReport(), nil, localrun.Plan{Tests: []localrun.PlannedTest{{Name: "compute-smoke", Required: true}}}, signer)
	att := filepath.Join(dir, attestFile)
	if p := attestProblems(t, dir, att, pub); len(p) != 0 {
		t.Fatalf("a freshly signed run does not verify: %v", p)
	}
	if err := os.WriteFile(tel, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := attestProblems(t, dir, att, pub); len(p) == 0 {
		t.Error("an artifact edited after signing still verifies against the attestation")
	}
}

func TestATelemetryFileInASanitisedResultIsRefused(t *testing.T) {
	dir := t.TempDir()
	tel, _ := fileSoakTelemetry(t, dir, "soak", 1)
	if err := os.WriteFile(filepath.Join(dir, sanitizedMarker), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := driftSeries(nil, []string{tel}); err == nil {
		t.Error("a telemetry artifact three levels inside a sanitised result was compared")
	}
}

func TestTwoTelemetryFilesUnderOneKeyAreRefused(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	ta, _ := fileSoakTelemetry(t, a, "soak", 1)
	tb, _ := fileSoakTelemetry(t, b, "soak", 1)
	// The same attempt of one test in two runs reports under one key.
	if _, err := driftSeries(nil, []string{ta, tb}); err == nil || !strings.Contains(err.Error(), "separate invocations") {
		t.Errorf("%s and %s under one key: %v", ta, tb, err)
	}
	// Two attempts of one test in one run (two segments of a soak) do not.
	tc, _ := fileSoakTelemetry(t, a, "soak", 2)
	if _, err := driftSeries(nil, []string{ta, tc}); err != nil {
		t.Errorf("two attempts of one soak: %v", err)
	}
}

func TestTelemetryName(t *testing.T) {
	for p, want := range map[string]string{
		"/r/artifacts/soak/attempt-1/telemetry.jsonl":  "soak/attempt-1",
		"/r/artifacts/soak/attempt-12/telemetry.jsonl": "soak/attempt-12",
		"/r/artifacts/soak/attempt-x/telemetry.jsonl":  "telemetry",
		"/r/other/soak/attempt-1/telemetry.jsonl":      "telemetry",
		"/logs/node-a-soak.log":                        "node-a-soak",
	} {
		if got := telemetryName(filepath.FromSlash(p)); got != want {
			t.Errorf("telemetryName(%q) = %q, want %q", p, got, want)
		}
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
