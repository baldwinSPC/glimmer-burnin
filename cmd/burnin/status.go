package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const statusUsage = `burnin status — is a journalled run running, stopped, dead or finished?

USAGE
  burnin status DIR

  DIR is a results directory a journalled "burnin run" wrote. The journal
  says which session last opened it; status asks whether that session still
  holds the lock every session keeps on DIR, which the kernel drops however
  the session ends. A session the journal left open that holds no lock is
  DEAD, whatever the journal last said was in flight: it was killed, crashed,
  or went down with the host or the session or scope that started it.
  Continue it with "burnin resume DIR".

EXIT CODES
  0  running, or finished
  1  the last session stopped or died without finishing: resume it
  3  DIR holds no journal this burnin can read
`

// The states a journalled run can be found in.
const (
	runFinished = "finished"
	runRunning  = "running"
	runStopped  = "stopped"
	runDied     = "died"
)

// runStatus is what "burnin status" found.
type runStatus struct {
	State string
	// Line is the one-line account for the operator.
	Line string
	// Session is the last session, when there is one.
	Session *sessionEntry
}

func runStatusCmd(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, statusUsage) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("status takes exactly one results directory"))
	}
	st, err := statusOf(fs.Arg(0))
	if err != nil {
		return exitWith(exitError, err)
	}
	printStatus(os.Stdout, st)
	if st.State == runStopped || st.State == runDied {
		return exitWith(exitFail, nil)
	}
	return nil
}

// statusOf reads dir's journal and decides what became of its last session.
func statusOf(dir string) (runStatus, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return runStatus{}, err
	}
	j, err := loadJournal(abs, time.Now)
	if err != nil {
		return runStatus{}, err
	}
	n := len(j.st.Sessions)
	if n == 0 {
		return runStatus{State: runDied, Line: fmt.Sprintf(
			"died: the run's first session never started; run `burnin resume %s`", abs)}, nil
	}
	last := j.st.Sessions[n-1]
	at := func(t *time.Time) string {
		if t == nil {
			return "an unrecorded time"
		}
		return t.UTC().Format(time.RFC3339)
	}
	why := ""
	if !j.st.Finished && last.End == "" {
		if why, err = sessionGone(abs, last); err != nil {
			return runStatus{}, err
		}
	}
	// The lock is taken only once burnin is up and dropped before its unit has
	// finished, so a unit systemd still counts as up is a running session even
	// where the lock says otherwise: a resume's unit starting (it reuses the
	// run's unit name), or the old one being torn down.
	if !j.st.Finished && (last.End != "" || why != "") && last.Unit != "" {
		if state, ok := unitRunning(last); ok {
			line := fmt.Sprintf("running: systemd unit %s is %s (session %d, pid %d)", last.Unit, state, last.N, last.PID)
			return runStatus{State: runRunning, Session: &last, Line: line}, nil
		}
	}
	switch {
	case j.st.Finished:
		return runStatus{State: runFinished, Session: &last, Line: fmt.Sprintf(
			"finished: session %d completed the run at %s", last.N, at(last.EndedAt))}, nil
	case last.End != "":
		return runStatus{State: runStopped, Session: &last, Line: fmt.Sprintf(
			"stopped: session %d ended (%s) at %s without finishing; run `burnin resume %s`",
			last.N, last.End, at(last.EndedAt), abs)}, nil
	}
	if why != "" {
		return runStatus{State: runDied, Session: &last, Line: "died: " + diedAccount(j, last, why) + "; run `burnin resume " + abs + "`"}, nil
	}
	line := fmt.Sprintf("running: session %d, pid %d, since %s", last.N, last.PID, last.StartedAt.UTC().Format(time.RFC3339))
	if last.Unit != "" {
		line += ", in systemd unit " + last.Unit
		if last.UserUnit {
			line += " (user)"
		}
	}
	if j.st.InFlight != nil || len(j.st.StageInFlight) > 0 {
		line += "; running " + j.inFlightWhat()
	}
	return runStatus{State: runRunning, Session: &last, Line: line}, nil
}

// unitRunning asks systemd for the ActiveState of the unit s ran in, and says
// whether that is one in which the unit may still be running burnin: active,
// activating, reloading, or deactivating (KillMode=mixed teardown). When
// systemctl cannot say, the lock alone decides.
func unitRunning(s sessionEntry) (state string, running bool) {
	args := []string{"show", "--property=ActiveState", "--value", "--", s.Unit}
	if s.UserUnit {
		args = append([]string{"--user"}, args...)
	}
	out, err := execOutput("systemctl", args...)
	if err != nil {
		return "", false
	}
	state = strings.TrimSpace(string(out))
	switch state {
	case "active", "activating", "reloading", "deactivating":
		return state, true
	}
	return state, false
}

// diedAccount is the account of a session that ended without a word.
func diedAccount(j *fileJournal, last sessionEntry, why string) string {
	during := ""
	if j.st.InFlight != nil || len(j.st.StageInFlight) > 0 {
		during = " during " + j.inFlightWhat()
	}
	return fmt.Sprintf("session %d (pid %d) died after %s without finishing%s (%s)",
		last.N, last.PID, lastHeard(j, last).UTC().Format(time.RFC3339), during, why)
}

// lastHeard is the last time the journal shows the session alive: its last
// write, or the session's start.
func lastHeard(j *fileJournal, last sessionEntry) time.Time {
	t := last.StartedAt
	if fi, err := os.Stat(filepath.Join(j.dir, journalName)); err == nil && fi.ModTime().After(t) {
		t = fi.ModTime()
	}
	return t
}

// sessionGone says why a session the journal left open cannot be running any
// more, or "" when it is. The authority is the lock every session holds on its
// results directory, which the kernel drops however the session ends
// (sessionLive, as the exited-container sweep asks it); the boot id only says
// why.
func sessionGone(dir string, s sessionEntry) (string, error) {
	live, err := sessionLive(lockLabel(dir))
	if err != nil {
		return "", fmt.Errorf("cannot tell whether session %d is alive: %w", s.N, err)
	}
	if live {
		return "", nil
	}
	return deathCause(s), nil
}

// deathCause says why a session that no longer holds its lock went.
func deathCause(s sessionEntry) string {
	if now := bootID(); s.BootID != "" && now != "" && now != s.BootID {
		return "the machine has rebooted since it started"
	}
	return "no process holds the directory's lock any more"
}

// printStatus writes st, with how to act on it.
func printStatus(w io.Writer, st runStatus) {
	fmt.Fprintln(w, "burnin:", st.Line)
	if st.State != runRunning || st.Session == nil {
		return
	}
	s := st.Session
	switch {
	case s.Unit != "" && s.UserUnit:
		fmt.Fprintf(w, "  stop it:  systemctl --user stop %s   (or kill %d)\n", s.Unit, s.PID)
	case s.Unit != "":
		fmt.Fprintf(w, "  stop it:  systemctl stop %s   (or kill %d)\n", s.Unit, s.PID)
	default:
		fmt.Fprintf(w, "  stop it:  kill %d\n", s.PID)
	}
}
