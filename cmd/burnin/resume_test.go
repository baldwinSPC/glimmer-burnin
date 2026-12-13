//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// ─── #759: a soak that survives a dropped session and a reboot ───────────────
//
// These drive real `burnin` processes (the test binary re-entering main) against
// the stub runtime, whose containers outlive the client that started them as a
// daemon's do. A crash is a SIGKILL at a chosen point in the journal; a reboot
// is that plus a resume.

// soakSuite is a 900-second soak in three 300-second segments. The stub runs
// each container for STUB_TICKS × 50 ms whatever it is asked for.
const soakSuite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: soak
spec:
  kind: custom
  durationSeconds: 900
  soak:
    segmentSeconds: 300
  runner:
    image: example.invalid/soak@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: soak
`

// stubEnv puts the stub runtime on PATH, for this process and its children.
func stubEnv(t *testing.T, ticks string) (state string) {
	t.Helper()
	binDir := t.TempDir()
	state = t.TempDir()
	src, err := os.ReadFile(filepath.Join("..", "..", "pkg", "localrun", "testdata", "stubruntime.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "docker"), src, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_STATE", state)
	t.Setenv("STUB_TICKS", ticks)
	// A resume right after a kill would otherwise wait out the whole create
	// window before its second look.
	old := createWindow
	createWindow = 0
	t.Cleanup(func() { createWindow = old })
	return state
}

// startCLI runs `burnin <args>` as its own process, in its own group.
func startCLI(t *testing.T, args ...string) (*exec.Cmd, *bytes.Buffer, chan struct{}) {
	t.Helper()
	cli := exec.Command(os.Args[0], "-test.run=^TestHelperProcessBurnin$")
	cli.Env = append(os.Environ(), "BURNIN_HELPER_ARGS="+strings.Join(args, "\x1f"))
	var stderr bytes.Buffer
	cli.Stderr = &stderr
	cli.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cli.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-cli.Process.Pid, syscall.SIGKILL)
		<-exited
	})
	return cli, &stderr, exited
}

// waitUnlocked waits for a killed session's lock on dir to be released. The
// kernel drops it when the last descriptor closes, which under load can trail
// the CLI's exit by a moment; a resume that raced it would be refused as a
// second session, which is right for a live one and noise in a test.
func waitUnlocked(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		unlock, err := lockDir(dir)
		if err == nil {
			unlock()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the killed session's lock on %s was never released: %v", dir, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readJournal(t *testing.T, dir string) journalState {
	t.Helper()
	j, err := loadJournal(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return j.st
}

// waitJournal polls the journal until cond holds.
func waitJournal(t *testing.T, dir string, stderr *bytes.Buffer, what string, cond func(journalState) bool) journalState {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		j, err := loadJournal(dir, time.Now)
		if err == nil && cond(j.st) {
			return j.st
		}
	}
	t.Fatalf("the journal never showed %s; stderr:\n%s", what, stderr.String())
	return journalState{}
}

// plainSuite is one test with no gate, which the stub's clean exit passes.
const plainSuite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: plain
spec:
  kind: custom
  runner:
    image: example.invalid/plain@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: plain
`

func midSoak(st journalState) bool {
	return st.InProgress != nil && st.InProgress.Segments != nil && st.InProgress.Segments.Completed >= 1 && st.InFlight != nil
}

func TestASoakKilledMidSegmentIsResumedSealedAndChained(t *testing.T) {
	state := stubEnv(t, "4")
	dir := filepath.Join(t.TempDir(), "results")
	suite := writeSuite(t, soakSuite)

	cli, stderr, exited := startCLI(t, "run", "-f", suite, "--node", "n1", "--runtime", "docker",
		"--results-dir", dir, "--max-interruptions", "1")
	st := waitJournal(t, dir, stderr, "a segment folded and the next in flight", midSoak)
	lost := *st.InFlight

	// The crash: no signal handler runs, nothing is filed, the container lives on.
	_ = syscall.Kill(cli.Process.Pid, syscall.SIGKILL)
	<-exited
	waitUnlocked(t, dir)
	if _, err := os.Stat(filepath.Join(dir, sumsFile)); err == nil {
		t.Fatal("a killed run left a top-level seal; it never got to file anything")
	}
	// The journal still has the segment in flight; status must not call that
	// running (#1155).
	if s, err := statusOf(dir); err != nil || s.State != runDied ||
		!strings.Contains(s.Line, fmt.Sprintf("session 1 (pid %d) died after", cli.Process.Pid)) ||
		!strings.Contains(s.Line, "burnin resume "+dir) {
		t.Errorf("status of a SIGKILLed session = %+v, %v; want died", s, err)
	}
	if problems, _ := verifyOne(filepath.Join(dir, sessionsName, "01")); len(problems) > 0 {
		t.Fatalf("session 1's evidence was not sealed as it was written: %v", problems)
	}

	// What a crash between a write and its reseal, and one mid-write, leave.
	late := filepath.Join(dir, sessionsName, "01", "records", "99999-attempt.json")
	if err := os.WriteFile(late, []byte(`{"kind":"attempt"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, partialPrefix+"journal"), []byte(`{"versi`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runResume([]string{dir}); err != nil {
		t.Fatalf("resume: %v", err)
	}

	st = readJournal(t, dir)
	if !st.Finished || len(st.Sessions) != 2 || st.Sessions[1].End != "completed" {
		t.Fatalf("journal after resume: finished=%v sessions=%+v", st.Finished, st.Sessions)
	}
	r := st.Settled[0]
	if r.Phase != api.RunPassed || r.Segments.Completed != 3 {
		t.Fatalf("the soak %s with %d/3 segments: %s", r.Phase, r.Segments.Completed, r.Message)
	}
	c := r.Segments.Continuity
	if c.Interruptions != 1 || !strings.HasPrefix(c.LastInterruption, "HostInterrupted: session 1 (pid ") {
		t.Errorf("continuity %+v; want the lost segment charged as one HostInterrupted interruption", c)
	}
	if c.ResumedFrom != "session 1" || c.SoakStartedAt == nil {
		t.Errorf("continuity %+v; want it to say what it continued and when the soak began", c)
	}

	// The container the dead session left was stopped by name before anything
	// else burned.
	argv, _ := os.ReadFile(filepath.Join(state, "argv"))
	if !strings.Contains(string(argv), "kill "+lost.Container+"\n") {
		t.Errorf("resume never stopped %s, the container the killed session left; runtime calls:\n%s", lost.Container, argv)
	}
	// And looked for every container labelled with the run, twice: once at
	// once and again after the create window (#1011).
	if n := strings.Count(string(argv), "ps --all --no-trunc --filter label="+localrun.LabelRun+"="+st.RunUID+" "); n != 2 {
		t.Errorf("resume looked for the run's labelled containers %d time(s); want 2; runtime calls:\n%s", n, argv)
	}

	var sess sessionRecord
	b, _ := os.ReadFile(filepath.Join(dir, sessionsName, "02", "session.json"))
	if err := json.Unmarshal(b, &sess); err != nil || sess.Resumed == nil {
		t.Fatalf("session 2 says nothing about what it resumed: %s", b)
	}
	if len(sess.Resumed.LateSealed) != 1 || sess.Resumed.LateSealed[0] != "records/99999-attempt.json" || sess.Resumed.DiscardedPartial != 1 {
		t.Errorf("resumed %+v; want the unsealed record sealed as found and the partial write discarded", sess.Resumed)
	}

	// Sealed, chained, verified — and the envelope is the soak's.
	if problems, err := verifyDir(dir); err != nil || len(problems) > 0 {
		t.Fatalf("verify: %v %v", problems, err)
	}
	var env contract.Envelope
	b, _ = os.ReadFile(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"))
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	if env.Run.UID != st.RunUID || env.Phase != string(api.RunPassed) || env.Results[0].Segments == nil || env.Results[0].Segments.Completed != 3 {
		t.Errorf("envelope run %s phase %s segments %+v; want the journal's run, Passed, 3/3", env.Run.UID, env.Phase, env.Results[0].Segments)
	}

	// Tampering with evidence from before the "reboot" is caught by its own
	// seal; resealing it to hide that breaks the chain instead.
	rec := filepath.Join(dir, sessionsName, "01", "session.json")
	orig, _ := os.ReadFile(rec)
	if err := os.WriteFile(rec, append(orig, ' '), 0o644); err != nil {
		t.Fatal(err)
	}
	if problems, _ := verifyDir(dir); !containsProblem(problems, "sessions/01: session.json has changed") {
		t.Errorf("a changed pre-reboot record was not caught: %v", problems)
	}
	if err := sealDir(filepath.Join(dir, sessionsName, "01")); err != nil {
		t.Fatal(err)
	}
	if problems, _ := verifyDir(dir); !containsProblem(problems, "is not the seal sessions/02 was continued from") {
		t.Errorf("resealing session 1 after it was continued was not caught: %v", problems)
	}
}

func containsProblem(problems []string, want string) bool {
	for _, p := range problems {
		if strings.Contains(p, want) {
			return true
		}
	}
	return false
}

func TestAResumeRefusesAnEditedSuite(t *testing.T) {
	stubEnv(t, "0")
	dir := filepath.Join(t.TempDir(), "results")
	suite := writeSuite(t, soakSuite)
	cli, stderr, exited := startCLI(t, "run", "-f", suite, "--node", "n1", "--runtime", "docker", "--results-dir", dir)
	waitJournal(t, dir, stderr, "a segment in flight", func(st journalState) bool { return st.InFlight != nil })
	_ = syscall.Kill(cli.Process.Pid, syscall.SIGKILL)
	<-exited
	waitUnlocked(t, dir)

	if err := os.WriteFile(suite, []byte(strings.Replace(soakSuite, "durationSeconds: 900", "durationSeconds: 600", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runResume([]string{dir})
	var ex *exitErr
	if !errors.As(err, &ex) || ex.code != exitError || !strings.Contains(err.Error(), "no longer resolves") {
		t.Fatalf("resume of an edited suite: %v; want a refusal, exit 3", err)
	}
}

func TestAResumeRefusesDifferentHardware(t *testing.T) {
	dir := t.TempDir()
	host := hostinfo.Host{Arch: "amd64", Kernel: "6.8.0", Accelerators: []hostinfo.Accelerator{
		{Vendor: "nvidia", DeviceID: "2335", PCIAddress: "0000:01:00.0"},
		{Vendor: "nvidia", DeviceID: "2335", PCIAddress: "0000:02:00.0"},
	}}
	j, err := newJournal(dir, journalState{RunUID: "u", Node: "n1", Host: factsOf(host), Cwd: dir}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.startSession(factsOf(host), nil); err != nil {
		t.Fatal(err)
	}
	defer func(p func() hostinfo.Host) { probeHost = p }(probeHost)

	// A kernel update across the reboot is recorded and allowed.
	updated := host
	updated.Kernel = "6.8.1"
	probeHost = func() hostinfo.Host { return updated }
	res, err := openResume(dir, time.Now)
	if err != nil {
		t.Fatalf("a kernel update refused the resume: %v", err)
	}
	if len(res.note.HostChanges) != 1 || !strings.Contains(res.note.HostChanges[0], "6.8.1") {
		t.Errorf("host changes %v; want the kernel update recorded", res.note.HostChanges)
	}

	// A GPU gone is a different machine.
	dir2 := t.TempDir()
	j2, _ := newJournal(dir2, journalState{RunUID: "u", Node: "n1", Host: factsOf(host), Cwd: dir2}, time.Now)
	if err := j2.startSession(factsOf(host), nil); err != nil {
		t.Fatal(err)
	}
	lostOne := host
	lostOne.Accelerators = host.Accelerators[:1]
	probeHost = func() hostinfo.Host { return lostOne }
	if _, err := openResume(dir2, time.Now); err == nil || !strings.Contains(err.Error(), "not the machine the soak started on") {
		t.Errorf("resume on a host missing an accelerator: %v; want a refusal", err)
	}
}

func TestAResumeRefusesWhileASessionHoldsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	if _, err := newJournal(dir, journalState{RunUID: "u"}, time.Now); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := openResume(dir, time.Now); err == nil || !strings.Contains(err.Error(), "another burnin session is running") {
		t.Errorf("resume of a directory a live session holds: %v; want a refusal", err)
	}
}

func TestAFinishedRunIsNeitherResumedNorOverwritten(t *testing.T) {
	stubEnv(t, "1")
	dir := filepath.Join(t.TempDir(), "results")
	suite := writeSuite(t, plainSuite)
	_ = runRun([]string{"-f", suite, "--node", "n1", "--runtime", "docker", "--results-dir", dir})
	if st := readJournal(t, dir); !st.Finished {
		t.Fatalf("journal after a completed run: %+v", st)
	}
	if problems, err := verifyDir(dir); err != nil || len(problems) > 0 {
		t.Fatalf("verify: %v %v", problems, err)
	}
	if err := runResume([]string{dir}); err == nil || !strings.Contains(err.Error(), "nothing to resume") {
		t.Errorf("resume of a finished run: %v", err)
	}
	if err := runRun([]string{"-f", suite, "--node", "n1", "--runtime", "docker", "--results-dir", dir}); err == nil ||
		!strings.Contains(err.Error(), "already holds a run's journal") {
		t.Errorf("a second run into the same directory: %v; want a refusal", err)
	}
}

func TestAHangupDoesNotStopARun(t *testing.T) {
	state := stubEnv(t, "20")
	dir := filepath.Join(t.TempDir(), "results")
	cli, stderr, exited := startCLI(t, "run", "-f", writeSuite(t, plainSuite), "--node", "n1", "--runtime", "docker", "--results-dir", dir)
	waitJournal(t, dir, stderr, "the test in flight", func(st journalState) bool { return st.InFlight != nil })
	// The journal records the test in flight before its runtime client starts.
	// Wait for the container, so the hangup cannot land in the instant the
	// client is forked but not yet in its own process group.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if m, _ := filepath.Glob(filepath.Join(state, "running.*")); len(m) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the container never started; stderr:\n%s", stderr.String())
		}
	}

	// What a dropped SSH session sends to the CLI's process group.
	_ = syscall.Kill(-cli.Process.Pid, syscall.SIGHUP)
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		t.Fatalf("the run never finished after a hangup; stderr:\n%s", stderr.String())
	}
	if st := readJournal(t, dir); !st.Finished || st.Settled[0].Phase != api.RunPassed {
		t.Errorf("after a hangup the run did not carry on to its verdict: %+v; stderr:\n%s", st.Settled, stderr.String())
	}
	argv, _ := os.ReadFile(filepath.Join(state, "argv"))
	if strings.Contains(string(argv), "\nkill ") {
		t.Errorf("a hangup stopped the container:\n%s", argv)
	}
}

func TestADetachedRunOutlivesItsLauncherAndFilesItsResults(t *testing.T) {
	stubEnv(t, "4")
	dir := filepath.Join(t.TempDir(), "results")
	logPath := filepath.Join(t.TempDir(), "soak.log")
	defer func(f func([]string) (*exec.Cmd, error)) { detachCommand = f }(detachCommand)
	// The setsid path; the systemd one is in detach_test.go.
	defer func(f func() bool) { systemdBooted = f }(systemdBooted)
	systemdBooted = func() bool { return false }
	detachCommand = func(args []string) (*exec.Cmd, error) {
		c := exec.Command(os.Args[0], "-test.run=^TestHelperProcessBurnin$")
		c.Env = append(os.Environ(), "BURNIN_HELPER_ARGS="+strings.Join(args, "\x1f"))
		return c, nil
	}

	if err := runRun([]string{"--detach", "--log", logPath, "-f", writeSuite(t, soakSuite), "--node", "n1",
		"--runtime", "docker", "--results-dir", dir}); err != nil {
		t.Fatalf("run --detach: %v", err)
	}
	st := readJournal(t, dir)
	for _, a := range st.Args {
		if a == "--detach" || a == "--log" {
			t.Errorf("the journal kept %s; a resume must not detach again unasked: %v", a, st.Args)
		}
	}
	var log bytes.Buffer
	st = waitJournal(t, dir, &log, "the detached run finish", func(st journalState) bool { return st.Finished })
	if st.Sessions[0].PID == os.Getpid() {
		t.Error("the run's session is this process; it did not detach")
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, sumsFile)); err == nil {
			break
		}
	}
	if problems, err := verifyDir(dir); err != nil || len(problems) > 0 {
		b, _ := os.ReadFile(logPath)
		t.Fatalf("verify: %v %v; log:\n%s", problems, err, b)
	}
	if b, _ := os.ReadFile(logPath); !strings.Contains(string(b), "test(s) on n1") {
		t.Errorf("the detached run's output did not reach its log:\n%s", b)
	}
}

func TestWithoutDetachStripsOnlyTheDetachFlags(t *testing.T) {
	got := withoutDetach([]string{"--detach", "-f", "s.yaml", "--log", "x.log", "--log=y.log", "-detach=true", "--results-dir", "r"})
	if want := "-f s.yaml --results-dir r"; strings.Join(got, " ") != want {
		t.Errorf("withoutDetach = %q, want %q", strings.Join(got, " "), want)
	}
}

func TestAStoppedRunsInterimResultsAreSupersededNotOverwritten(t *testing.T) {
	stubEnv(t, "0")
	dir := filepath.Join(t.TempDir(), "results")
	cli, stderr, exited := startCLI(t, "run", "-f", writeSuite(t, plainSuite), "--node", "n1", "--runtime", "docker",
		"--results-dir", dir, "--retry-on-error", "1")
	waitJournal(t, dir, stderr, "the test in flight", func(st journalState) bool { return st.InFlight != nil })

	// A stop someone asked for: the run stops its container, files an interim
	// Error and seals it, and says how to continue.
	_ = syscall.Kill(cli.Process.Pid, syscall.SIGTERM)
	<-exited
	if !strings.Contains(stderr.String(), "burnin resume "+dir) {
		t.Errorf("a stopped run did not say how to continue it:\n%s", stderr.String())
	}
	if problems, err := verifyDir(dir); err != nil || len(problems) > 0 {
		t.Fatalf("the stopped run's interim results are not sealed: %v %v", problems, err)
	}

	t.Setenv("STUB_TICKS", "2")
	if err := runResume([]string{dir}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	st := readJournal(t, dir)
	r := st.Settled[0]
	if r.Phase != api.RunPassed || r.ErrorRetries != 1 || !strings.HasPrefix(r.Attempts[0].Message, "HostInterrupted: session 1 was stopped") {
		t.Errorf("result %s, retries %d, first attempt %q; want the stopped attempt charged to the retry it had", r.Phase, r.ErrorRetries, r.Attempts[0].Message)
	}
	for _, name := range []string{"run.json", "envelopes/001-RunPhaseChanged.json", sumsFile} {
		if _, err := os.Stat(filepath.Join(dir, sessionsName, "01", "superseded", name)); err != nil {
			t.Errorf("the stopped session's %s was not kept in its superseded/: %v", name, err)
		}
	}
	if problems, err := verifyDir(dir); err != nil || len(problems) > 0 {
		t.Fatalf("verify: %v %v", problems, err)
	}
}

// lateCreate is a runtime whose killed session's container is created only
// after the resume's first look has been answered.
type lateCreate struct {
	looks   int
	stopped []string
}

func (l *lateCreate) ListRun(string) ([]string, error) {
	l.looks++
	if l.looks == 1 {
		return nil, nil
	}
	return []string{"burnin-late"}, nil
}

func (l *lateCreate) StopContainer(name string) (string, bool) {
	l.stopped = append(l.stopped, name)
	return "killed container " + name, true
}

// #1011: the orphan a killed session's client created after the resume first
// looked is stopped, and the new session's record says so.
func TestAResumeRecordsAContainerCreatedAfterItFirstLooked(t *testing.T) {
	old := createWindow
	createWindow = 50 * time.Millisecond
	t.Cleanup(func() { createWindow = old })

	j := &fileJournal{st: journalState{RunUID: "run-1", InFlight: &localrun.InFlight{Test: "soak", StartedAt: time.Now()}}}
	note := &resumeNote{}
	rt := &lateCreate{}
	sweepRunContainers(context.Background(), rt, j, note)

	if len(rt.stopped) != 1 || rt.stopped[0] != "burnin-late" {
		t.Fatalf("stopped %v; want the late-created container", rt.stopped)
	}
	if note.RunContainers == nil || len(note.RunContainers.Orphans) != 1 || !strings.Contains(note.RunContainers.Orphans[0], "burnin-late") {
		t.Fatalf("note %+v; want the orphan recorded as evidence", note.RunContainers)
	}
	b, _ := json.Marshal(note)
	if !strings.Contains(string(b), `"runContainers":{"orphans":["killed container burnin-late"]}`) {
		t.Errorf("session record %s; want the orphan in runContainers", b)
	}
}

// A killed session's stage members are in flight together with no single
// InFlight: the latest member's start still makes the resume wait for, and
// stop, a container its client created late.
func TestAResumeWaitsOnAStageMemberInFlight(t *testing.T) {
	old := createWindow
	createWindow = 50 * time.Millisecond
	t.Cleanup(func() { createWindow = old })

	now := time.Now()
	j := &fileJournal{st: journalState{RunUID: "run-1", StageInFlight: []localrun.InFlight{
		{Test: "burn", StartedAt: now.Add(-time.Hour)},
		{Test: "mem", StartedAt: now},
	}}}
	note := &resumeNote{}
	rt := &lateCreate{}
	sweepRunContainers(context.Background(), rt, j, note)

	if len(rt.stopped) != 1 || rt.stopped[0] != "burnin-late" {
		t.Fatalf("stopped %v; want the stage member's late-created container", rt.stopped)
	}
}
