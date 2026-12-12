// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
