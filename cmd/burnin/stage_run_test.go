package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// ─── #966: a mixed-load stage under burnin run ───────────────────────────────

// stagedSuite is two members of one stage. The stub runs each container for
// STUB_TICKS × 50 ms, or until it is killed when STUB_TICKS is 0.
const stagedSuite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: gpu
spec:
  kind: custom
  durationSeconds: 300
  runner:
    image: example.invalid/gpu@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: mem
spec:
  kind: custom
  durationSeconds: 600
  runner:
    image: example.invalid/mem@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: gpu
      stage: mix
    - testRef: mem
      stage: mix
`

func finalEnvelope(t *testing.T, dir string) contract.Envelope {
	t.Helper()
	var env contract.Envelope
	b, err := os.ReadFile(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestAStageRunsItsMembersTogetherAndDeliversItsFold(t *testing.T) {
	stubEnv(t, "6")
	dir := filepath.Join(t.TempDir(), "results")
	_, stderr, exited := startCLI(t, "run", "-f", writeSuite(t, stagedSuite), "--node", "n1",
		"--runtime", "docker", "--results-dir", dir)
	// Both members are in flight together before either has settled.
	waitJournal(t, dir, stderr, "both stage members in flight", func(st journalState) bool {
		return len(st.StageInFlight) == 2
	})
	<-exited

	st := readJournal(t, dir)
	if !st.Finished || len(st.Settled) != 2 || st.StageInFlight != nil {
		t.Fatalf("journal: finished=%v settled=%d inFlight=%v; stderr:\n%s", st.Finished, len(st.Settled), st.StageInFlight, stderr)
	}
	env := finalEnvelope(t, dir)
	if env.Phase != string(api.RunPassed) || len(env.Stages) != 1 {
		t.Fatalf("envelope phase %s stages %+v; want Passed with the stage folded; stderr:\n%s", env.Phase, env.Stages, stderr)
	}
	s := env.Stages[0]
	if s.Name != "mix" || s.Phase != string(api.RunPassed) || s.WindowSeconds != 600 || s.OverlapStart == nil ||
		strings.Join(s.Tests, ",") != "gpu,mem" {
		t.Errorf("stage %+v; want mix Passed over gpu and mem, a 600 s window and a measured overlap", s)
	}
}

// A session killed mid-stage leaves every member's container burning. The
// resume stops all of them, and does not run the stage again in part: each
// member is an Error charged as the interruption, and so is the stage.
func TestAStageKilledMidWindowIsChargedOnResumeAndItsContainersStopped(t *testing.T) {
	state := stubEnv(t, "0")
	dir := filepath.Join(t.TempDir(), "results")
	cli, stderr, exited := startCLI(t, "run", "-f", writeSuite(t, stagedSuite), "--node", "n1",
		"--runtime", "docker", "--results-dir", dir)
	st := waitJournal(t, dir, stderr, "both stage members in flight", func(st journalState) bool {
		return len(st.StageInFlight) == 2
	})
	// Both containers running, not just journalled as about to start.
	for _, f := range st.StageInFlight {
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(state, "running."+f.Container)); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s's container never started; stderr:\n%s", f.Test, stderr)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	_ = syscall.Kill(cli.Process.Pid, syscall.SIGKILL)
	<-exited
	waitUnlocked(t, dir)
	before, _ := os.ReadFile(filepath.Join(state, "argv"))

	// The run settles Error, so the resume exits with the run's code.
	var ee *exitErr
	if err := runResume([]string{dir}); err != nil && (!errors.As(err, &ee) || ee.err != nil) {
		t.Fatalf("resume: %v", err)
	}
	argv, _ := os.ReadFile(filepath.Join(state, "argv"))
	for _, f := range st.StageInFlight {
		if !strings.Contains(string(argv), "kill "+f.Container+"\n") {
			t.Errorf("resume never stopped %s (%s); runtime calls:\n%s", f.Container, f.Test, argv)
		}
	}
	runs := func(b []byte) int {
		n := 0
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "run ") {
				n++
			}
		}
		return n
	}
	if added := runs(argv) - runs(before); added != 0 {
		t.Errorf("the resume started %d container(s); an interrupted stage is not run again in part", added)
	}
	env := finalEnvelope(t, dir)
	if env.Phase != string(api.RunError) || len(env.Stages) != 1 || env.Stages[0].Phase != string(api.RunError) {
		t.Fatalf("envelope phase %s stages %+v; want the run and the stage Error", env.Phase, env.Stages)
	}
	for _, r := range env.Results {
		if r.Phase != string(api.RunError) || !strings.HasPrefix(r.Message, "HostInterrupted") {
			t.Errorf("%s: %s %q; want an Error charged as the interruption", r.Name, r.Phase, r.Message)
		}
	}
}
