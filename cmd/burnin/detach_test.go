package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ─── #1155: --detach must outlive the session's systemd scope ────────────────

// fakeSystemd stands in for systemd: systemd-run is recorded and, when
// startSession is set, opens a session in dir's journal as the unit's burnin
// would; systemctl answers ActiveState and MainPID from state.
type fakeSystemd struct {
	t            *testing.T
	dir          string
	startSession bool
	runErr       error
	activeState  string

	runArgv []string
}

const fakeSystemdRun = "/fake/bin/systemd-run"

func installFakeSystemd(t *testing.T, euid int, linger bool) *fakeSystemd {
	t.Helper()
	f := &fakeSystemd{t: t, activeState: "active"}
	oldBooted, oldLook, oldExe, oldEuid, oldExec, oldLinger, oldWait :=
		systemdBooted, lookSystemdRun, burninExe, geteuid, execOutput, lingerEnabled, detachWait
	t.Cleanup(func() {
		systemdBooted, lookSystemdRun, burninExe, geteuid, execOutput, lingerEnabled, detachWait =
			oldBooted, oldLook, oldExe, oldEuid, oldExec, oldLinger, oldWait
	})
	systemdBooted = func() bool { return true }
	lookSystemdRun = func() (string, error) { return fakeSystemdRun, nil }
	burninExe = func() (string, error) { return "/usr/local/bin/burnin", nil }
	geteuid = func() int { return euid }
	lingerEnabled = func() (string, bool) { return "alice", linger }
	detachWait = 300 * time.Millisecond
	execOutput = func(name string, args ...string) ([]byte, error) {
		switch name {
		case fakeSystemdRun:
			f.runArgv = args
			if f.runErr != nil {
				return []byte("Failed to start transient service unit: Unit already exists."), f.runErr
			}
			if f.startSession {
				f.writeSession(4242)
			}
			return nil, nil
		case "systemctl":
			switch {
			case contains(args, "--property=ActiveState"):
				return []byte(f.activeState + "\n"), nil
			case contains(args, "--property=MainPID"):
				return []byte("4243\n"), nil
			}
		}
		t.Errorf("unexpected command %s %q", name, args)
		return nil, errors.New("unexpected")
	}
	return f
}

// writeSession is what the unit's burnin does first: open session 1.
func (f *fakeSystemd) writeSession(pid int) {
	f.t.Helper()
	st := journalState{Version: 1, RunUID: f.setenv(detachedUIDEnv),
		Sessions: []sessionEntry{{N: 1, PID: pid, StartedAt: time.Now().UTC(), Unit: f.setenv(detachedUnitEnv)}}}
	b, _ := json.Marshal(st)
	if err := os.MkdirAll(f.dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, journalName), b, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// setenv is the value systemd-run was told to set for k.
func (f *fakeSystemd) setenv(k string) string {
	for _, a := range f.runArgv {
		if v, ok := strings.CutPrefix(a, "--setenv="+k+"="); ok {
			return v
		}
	}
	return ""
}

// captureOutput runs fn with stdout and stderr captured.
func captureOutput(t *testing.T, fn func() error) (stdout, stderr string, err error) {
	t.Helper()
	or, ow, _ := os.Pipe()
	er, ew, _ := os.Pipe()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = ow, ew
	var ob, eb bytes.Buffer
	done := make(chan struct{}, 2)
	go func() { _, _ = ob.ReadFrom(or); done <- struct{}{} }()
	go func() { _, _ = eb.ReadFrom(er); done <- struct{}{} }()
	err = fn()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = ow.Close()
	_ = ew.Close()
	<-done
	<-done
	return ob.String(), eb.String(), err
}

func TestADetachedRootRunIsASystemUnitNamedAfterTheRun(t *testing.T) {
	f := installFakeSystemd(t, 0, false)
	f.dir = filepath.Join(t.TempDir(), "results")
	f.startSession = true
	logPath := filepath.Join(t.TempDir(), "soak.log")
	t.Setenv("BURNIN_INTEGRATE_CREDENTIAL", "s3cret")
	t.Setenv("DOCKER_HOST", "unix:///run/docker.sock")

	out, errOut, err := captureOutput(t, func() error {
		return startDetached([]string{"run", "-f", "suite.yaml", "--results-dir", f.dir}, f.dir, logPath)
	})
	if err != nil {
		t.Fatalf("startDetached: %v\n%s", err, errOut)
	}
	uid := f.setenv(detachedUIDEnv)
	if !runUIDPattern.MatchString(uid) {
		t.Fatalf("the unit was not given a run id: %q", f.runArgv)
	}
	unit := "burnin-" + uid + ".service"
	for _, want := range []string{"--unit=" + unit, "--collect", "--same-dir", "--property=KillMode=mixed",
		"--property=StandardOutput=append:" + logPath, "--property=StandardError=append:" + logPath,
		"--setenv=" + detachedEnv + "=1", "--setenv=" + detachedUnitEnv + "=" + unit,
		"--setenv=DOCKER_HOST=unix:///run/docker.sock"} {
		if !contains(f.runArgv, want) {
			t.Errorf("systemd-run was not given %s: %q", want, f.runArgv)
		}
	}
	if contains(f.runArgv, "--user") {
		t.Errorf("root's run went into a user manager: %q", f.runArgv)
	}
	if strings.Contains(strings.Join(f.runArgv, " "), "s3cret") {
		t.Errorf("a credential was put in the unit's environment, which every user can read: %q", f.runArgv)
	}
	if tail := strings.Join(f.runArgv, " "); !strings.HasSuffix(tail, "-- /usr/local/bin/burnin run -f suite.yaml --results-dir "+f.dir) {
		t.Errorf("the unit does not run the burnin command: %q", f.runArgv)
	}
	for _, want := range []string{"running in the background as pid 4242, in systemd unit " + unit,
		"systemctl stop " + unit, "systemctl status " + unit, "burnin status " + f.dir, "tail -f " + logPath} {
		if !strings.Contains(out, want) {
			t.Errorf("the launcher did not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(errOut, "linger") {
		t.Errorf("root was warned about linger:\n%s", errOut)
	}
}

func TestADetachedUserRunIsAUserUnitAndWarnsWithoutLinger(t *testing.T) {
	for _, linger := range []bool{false, true} {
		f := installFakeSystemd(t, 1000, linger)
		f.dir = filepath.Join(t.TempDir(), "results")
		f.startSession = true
		out, errOut, err := captureOutput(t, func() error {
			return startDetached([]string{"run", "--results-dir", f.dir}, f.dir, "")
		})
		if err != nil {
			t.Fatalf("startDetached: %v", err)
		}
		if len(f.runArgv) == 0 || f.runArgv[0] != "--user" {
			t.Errorf("a non-root run was not put in the user's manager: %q", f.runArgv)
		}
		if !strings.Contains(out, "systemctl --user stop burnin-") {
			t.Errorf("the stop instruction is not for a user unit:\n%s", out)
		}
		if warned := strings.Contains(errOut, "loginctl enable-linger alice"); warned == linger {
			t.Errorf("linger=%v, warned=%v:\n%s", linger, warned, errOut)
		}
		if !strings.Contains(out, "output:   "+filepath.Clean(f.dir)+".log") {
			t.Errorf("the default log is not beside the results:\n%s", out)
		}
	}
}

func TestADetachedResumeReusesTheRunsUnitName(t *testing.T) {
	f := installFakeSystemd(t, 0, false)
	f.dir = t.TempDir()
	uid := "0123456789abcdef0123456789abcdef"
	st := journalState{Version: 1, RunUID: uid, Sessions: []sessionEntry{{N: 1, PID: 1, End: "stopped: x"}}}
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(f.dir, journalName), b, 0o644); err != nil {
		t.Fatal(err)
	}
	f.activeState = "inactive" // and it dies at once
	_, _, err := captureOutput(t, func() error { return startDetached([]string{"resume", f.dir}, f.dir, "") })
	if !contains(f.runArgv, "--unit=burnin-"+uid+".service") {
		t.Errorf("a resume's unit is not named after the run: %q", f.runArgv)
	}
	if err == nil || !strings.Contains(err.Error(), "exited before it got going") {
		t.Errorf("a unit that died before opening its session was reported started: %v", err)
	}
}

func TestADetachThatSystemdRefusesFails(t *testing.T) {
	f := installFakeSystemd(t, 0, false)
	f.dir = filepath.Join(t.TempDir(), "results")
	f.runErr = errors.New("exit status 1")
	out, _, err := captureOutput(t, func() error { return startDetached([]string{"run"}, f.dir, "") })
	if err == nil || !strings.Contains(err.Error(), "Unit already exists") {
		t.Errorf("systemd-run's refusal was not reported: %v", err)
	}
	if strings.Contains(out, "running in the background") {
		t.Errorf("a run that never started was reported running:\n%s", out)
	}
}

func TestDetachWithoutSystemdRunDoesNotFallBackToTheScope(t *testing.T) {
	installFakeSystemd(t, 0, false)
	lookSystemdRun = func() (string, error) { return "", errors.New("not found") }
	called := false
	defer func(f func([]string) (*exec.Cmd, error)) { detachCommand = f }(detachCommand)
	detachCommand = func([]string) (*exec.Cmd, error) { called = true; return nil, errors.New("no") }
	_, _, err := captureOutput(t, func() error { return startDetached([]string{"run"}, t.TempDir(), "") })
	if err == nil || !strings.Contains(err.Error(), "systemd-run was not found") || called {
		t.Errorf("systemd without systemd-run: err=%v, setsid used=%v", err, called)
	}
}

func TestOnlyALauncherMintedRunUIDIsTaken(t *testing.T) {
	t.Setenv(detachedUIDEnv, "0123456789abcdef0123456789abcdef")
	t.Setenv(detachedEnv, "")
	if got := detachedRunUID(); got != "" {
		t.Errorf("a run id was taken from the environment of a run nobody detached: %q", got)
	}
	t.Setenv(detachedEnv, "1")
	if got := detachedRunUID(); got != "0123456789abcdef0123456789abcdef" {
		t.Errorf("detachedRunUID = %q", got)
	}
	t.Setenv(detachedUIDEnv, "../../etc")
	if got := detachedRunUID(); got != "" {
		t.Errorf("a malformed run id was taken: %q", got)
	}
}

func TestADetachRefusesAJournalWithATamperedRunUID(t *testing.T) {
	f := installFakeSystemd(t, 0, false)
	f.dir = t.TempDir()
	st := journalState{Version: 1, RunUID: "x --property=ExecStartPre=/bin/evil",
		Sessions: []sessionEntry{{N: 1, PID: 1, End: "stopped: x"}}}
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(f.dir, journalName), b, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := captureOutput(t, func() error { return startDetached([]string{"resume", f.dir}, f.dir, "") })
	if err == nil || !strings.Contains(err.Error(), "run id") {
		t.Errorf("a tampered run id was not refused with a clear error: %v", err)
	}
	if f.runArgv != nil {
		t.Errorf("a tampered run id reached systemd-run: %q", f.runArgv)
	}
}

func TestADetachRefusesNewlinesInWhatItHandsSystemd(t *testing.T) {
	cases := map[string]func(t *testing.T) (logPath string){
		"setenv value with a newline": func(t *testing.T) string {
			t.Setenv("DOCKER_HOST", "unix:///x\nExecStartPre=/bin/evil")
			return filepath.Join(t.TempDir(), "a.log")
		},
		"log path with a newline": func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "a\nb.log")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := installFakeSystemd(t, 0, false)
			f.dir = filepath.Join(t.TempDir(), "results")
			logPath := setup(t)
			_, _, err := captureOutput(t, func() error { return startDetached([]string{"run"}, f.dir, logPath) })
			if err == nil || !strings.Contains(err.Error(), "newline or NUL") {
				t.Errorf("err = %v; want a newline-or-NUL refusal", err)
			}
			if f.runArgv != nil {
				t.Errorf("systemd-run was called: %q", f.runArgv)
			}
		})
	}
}
