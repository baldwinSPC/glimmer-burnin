//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"os"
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

var started = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

// A journal whose open session holds no lock: what a SIGKILLed session, or one
// torn down with its scope, leaves.
func TestStatusReportsASessionWithoutItsLockAsDied(t *testing.T) {
	dir := writeStatusJournal(t, journalState{RunUID: "u",
		Sessions: []sessionEntry{{N: 1, PID: 4242, BootID: bootID(), StartedAt: started}},
		InFlight: &localrun.InFlight{Test: "soak", Segment: 1, Attempt: 1}})
	st, err := statusOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != runDied {
		t.Fatalf("a session holding no lock, with an attempt in flight, is %q: %s", st.State, st.Line)
	}
	for _, want := range []string{"session 1 (pid 4242) died after", "without finishing", "during segment 1 of soak",
		"no process holds the directory's lock", "run `burnin resume " + dir + "`"} {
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

func TestStatusReportsASessionHoldingItsLockAsRunning(t *testing.T) {
	dir := writeStatusJournal(t, journalState{RunUID: "u",
		Sessions: []sessionEntry{{N: 2, PID: 4242, BootID: bootID(), StartedAt: started, Unit: "burnin-u.service"}}})
	unlock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	st, err := statusOf(dir)
	if err != nil || st.State != runRunning {
		t.Fatalf("a session holding its lock is %q (%v): %s", st.State, err, st.Line)
	}
	out, _, err := captureOutput(t, func() error { return runStatusCmd([]string{dir}) })
	if err != nil || !strings.Contains(out, "systemctl stop burnin-u.service") {
		t.Errorf("status of a running unit: %v\n%s", err, out)
	}
}

func TestStatusSaysADeadSessionsHostRebooted(t *testing.T) {
	if bootID() == "" {
		t.Skip("no boot id to read here")
	}
	st, err := statusOf(writeStatusJournal(t, journalState{RunUID: "u",
		Sessions: []sessionEntry{{N: 1, PID: 1, BootID: "an-earlier-boot", StartedAt: started}}}))
	if err != nil || st.State != runDied || !strings.Contains(st.Line, "rebooted") {
		t.Errorf("rebooted: state %q (%v): %s", st.State, err, st.Line)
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
