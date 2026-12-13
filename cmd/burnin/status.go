package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const statusUsage = `burnin status — is a journalled run running, stopped, dead or finished?

USAGE
  burnin status DIR

  DIR is a results directory a journalled "burnin run" wrote. The journal
  says which session last opened it; status asks the kernel whether that
  session is still alive. A session whose process is gone, whose pid now
  belongs to another process, or whose machine has rebooted since is DEAD,
  whatever the journal last said was in flight: it was killed, crashed, or
  went down with the session or scope that started it. Continue it with
  "burnin resume DIR".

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
	switch {
	case j.st.Finished:
		return runStatus{State: runFinished, Session: &last, Line: fmt.Sprintf(
			"finished: session %d completed the run at %s", last.N, at(last.EndedAt))}, nil
	case last.End != "":
		return runStatus{State: runStopped, Session: &last, Line: fmt.Sprintf(
			"stopped: session %d ended (%s) at %s without finishing; run `burnin resume %s`",
			last.N, last.End, at(last.EndedAt), abs)}, nil
	}
	if why := sessionGone(last); why != "" {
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
// more, or "" when it may be.
func sessionGone(s sessionEntry) string {
	if now := bootID(); s.BootID != "" && now != "" && now != s.BootID {
		return "the machine has rebooted since it started"
	}
	exists, known := processExists(s.PID)
	if !known {
		return ""
	}
	if !exists {
		return fmt.Sprintf("pid %d is gone", s.PID)
	}
	if s.ProcStart != 0 {
		if now := procStartTime(s.PID); now != 0 && now != s.ProcStart {
			return fmt.Sprintf("pid %d now belongs to another process", s.PID)
		}
	}
	if procState(s.PID) == "Z" {
		return fmt.Sprintf("pid %d has exited and not been reaped", s.PID)
	}
	return ""
}

// procStat is the fields of /proc/PID/stat after the command name, or nil
// where there is none to read.
func procStat(pid int) []string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return nil
	}
	// The command name is in parentheses and may hold spaces or parentheses
	// of its own; the fields resume after the last ")".
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 {
		return nil
	}
	return strings.Fields(string(b[i+1:]))
}

// procStartTime is when pid started, in clock ticks since boot (field 22 of
// /proc/PID/stat), or 0 where there is none to read.
func procStartTime(pid int) uint64 {
	f := procStat(pid)
	// Field 3 (state) is f[0], so field 22 is f[19].
	if len(f) < 20 {
		return 0
	}
	v, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// procState is pid's state letter (field 3 of /proc/PID/stat), or "".
func procState(pid int) string {
	if f := procStat(pid); len(f) > 0 {
		return f[0]
	}
	return ""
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
