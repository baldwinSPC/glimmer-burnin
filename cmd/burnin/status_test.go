package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// ─── #1155: a dead session is not a running one ──────────────────────────────

func writeStatusJournal(t *testing.T, st journalState) string {
	t.Helper()
	dir := t.TempDir()
	st.Version = 1
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, journalName), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// deadPID is the pid of a process that has exited and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(exe, "-test.run=^$")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

var started = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

func TestStatusReportsADeadPIDAsDied(t *testing.T) {
	if _, known := processExists(1); !known {
		t.Skip("this platform cannot tell whether a pid is alive")
	}
	pid := deadPID(t)
	dir := writeStatusJournal(t, journalState{RunUID: "u",
		Sessions: []sessionEntry{{N: 1, PID: pid, BootID: bootID(), StartedAt: started}},
		InFlight: &localrun.InFlight{Test: "soak", Segment: 1, Attempt: 1}})
	st, err := statusOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != runDied {
		t.Fatalf("a session whose pid is gone, with an attempt in flight, is %q: %s", st.State, st.Line)
	}
	for _, want := range []string{"session 1", "died after", "without finishing", "during segment 1 of soak",
		"run `burnin resume " + dir + "`"} {
		if !strings.Contains(st.Line, want) {
			t.Errorf("status line lacks %q: %s", want, st.Line)
		}
	}
	var ex *exitErr
	_, _, err = captureOutput(t, func() error { return runStatusCmd([]string{dir}) })
	if !errors.As(err, &ex) || ex.code != exitFail {
		t.Errorf("status of a dead run exited %v; want %d", err, exitFail)
	}
}

func TestStatusReportsALiveSessionAsRunning(t *testing.T) {
	if _, known := processExists(1); !known {
		t.Skip("this platform cannot tell whether a pid is alive")
	}
	me := os.Getpid()
	dir := writeStatusJournal(t, journalState{RunUID: "u",
		Sessions: []sessionEntry{{N: 2, PID: me, BootID: bootID(), ProcStart: procStartTime(me), StartedAt: started,
			Unit: "burnin-u.service"}}})
	st, err := statusOf(dir)
	if err != nil || st.State != runRunning {
		t.Fatalf("a live session is %q (%v): %s", st.State, err, st.Line)
	}
	out, _, err := captureOutput(t, func() error { return runStatusCmd([]string{dir}) })
	if err != nil || !strings.Contains(out, "systemctl stop burnin-u.service") {
		t.Errorf("status of a running unit: %v\n%s", err, out)
	}
}

func TestStatusReportsAReusedPIDOrANewBootAsDied(t *testing.T) {
	me := os.Getpid()
	start := procStartTime(me)
	if start == 0 || bootID() == "" {
		t.Skip("no /proc here to read a process's start time or the boot id from")
	}
	for name, s := range map[string]sessionEntry{
		"another process": {N: 1, PID: me, BootID: bootID(), ProcStart: start + 1, StartedAt: started},
		"rebooted":        {N: 1, PID: me, BootID: "an-earlier-boot", ProcStart: start, StartedAt: started},
	} {
		st, err := statusOf(writeStatusJournal(t, journalState{RunUID: "u", Sessions: []sessionEntry{s}}))
		if err != nil || st.State != runDied {
			t.Errorf("%s: state %q (%v): %s", name, st.State, err, st.Line)
		}
	}
}

func TestStatusOfStoppedAndFinishedRuns(t *testing.T) {
	ended := started.Add(time.Hour)
	stopped, err := statusOf(writeStatusJournal(t, journalState{RunUID: "u",
		Sessions: []sessionEntry{{N: 1, PID: 1, StartedAt: started, EndedAt: &ended, End: "stopped: by SIGINT or SIGTERM"}}}))
	if err != nil || stopped.State != runStopped || !strings.Contains(stopped.Line, "burnin resume") {
		t.Errorf("stopped: %+v %v", stopped, err)
	}
	done, err := statusOf(writeStatusJournal(t, journalState{RunUID: "u", Finished: true,
		Sessions: []sessionEntry{{N: 1, PID: 1, StartedAt: started, EndedAt: &ended, End: "completed"}}}))
	if err != nil || done.State != runFinished {
		t.Errorf("finished: %+v %v", done, err)
	}
	if _, err := statusOf(t.TempDir()); err == nil {
		t.Error("a directory without a journal had a status")
	}
}
