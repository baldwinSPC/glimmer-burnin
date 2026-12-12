package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

const resumeUsage = `burnin resume — continue a run after a reboot, a crash or a stop

USAGE
  burnin resume [--detach] [--log FILE] DIR

  DIR is a results directory a journalled "burnin run" wrote (one given
  --results-dir, without --role or --rank). The run continues where its last
  session stopped, under the same run id, with the same suite, flags and
  interruption budget:

  - Tests that settled are not run again.
  - The attempt that was running is charged as a HostInterrupted interruption:
    to --max-interruptions while that lasts, then to --retry-on-error, as the
    operator charges a pod lost to the cluster. A soak continues at the segment
    it lost; nothing a finished segment measured is lost, and nothing is
    counted twice.
  - The time the host sat without load is recorded as a gap in the soak's
    continuity (maxLoadGapSeconds, loadDutyPct).
  - A container the last session left running is stopped first: every one
    labelled with the run's id, and, when an attempt was in flight, every one
    found again once its runtime could no longer still be creating it (up to
    a minute after it started). Any found that late is recorded.

  It REFUSES, and changes nothing, when:
  - another session is still running the directory;
  - the run already finished;
  - the machine's accelerators or architecture differ from the soak's start
    (a kernel or OS change is recorded and allowed);
  - the suite no longer resolves to the plan the run started with;
  - evidence an earlier session sealed has changed.

  Every session's records are sealed as they are written, in sessions/NN/,
  each chained to the one before; "burnin verify DIR" checks them all.

EXIT CODES
  as "burnin run"; 3 for a refusal
`

// resumeRun is a journal re-opened for a new session, with what the checks
// before it found.
type resumeRun struct {
	dir   string
	j     *fileJournal
	note  *resumeNote
	host  hostFacts
	cause string
	// from names the session being continued.
	from string
}

func runResume(args []string) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, resumeUsage) }
	detach := fs.Bool("detach", false, "run in the background, surviving the session")
	logPath := fs.String("log", "", "where a detached run writes its output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("resume takes exactly one results directory"))
	}
	dir, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return exitWith(exitError, err)
	}
	if *detach && os.Getenv(detachedEnv) == "" {
		return startDetached(append([]string{"resume"}, withoutDetach(args)...), dir, *logPath)
	}

	res, err := openResume(dir, time.Now)
	if err != nil {
		return exitWith(exitError, err)
	}
	defer res.j.unlock()
	fmt.Fprintf(os.Stderr, "burnin: resuming %s as session %d: %s\n", dir, len(res.j.st.Sessions)+1, res.cause)
	for _, c := range res.note.HostChanges {
		warn("the host changed since the soak started, and the soak continues: %s", c)
	}
	if len(res.note.LateSealed) > 0 {
		warn("session %d ended before sealing %d record(s); sealed now, as found: %s",
			len(res.j.st.Sessions), len(res.note.LateSealed), strings.Join(res.note.LateSealed, ", "))
	}

	// The same invocation, from where it was made, so relative paths in it
	// mean what they meant.
	if err := os.Chdir(res.j.st.Cwd); err != nil {
		return exitWith(exitError, fmt.Errorf("the run was started in %s, which is gone: %w", res.j.st.Cwd, err))
	}
	return runRunWith(res.j.st.Args, res)
}

// openResume takes the directory's lock and decides whether, and how, the run
// in it can continue. It refuses before anything is changed but the tidying
// prepareResume records.
func openResume(dir string, now func() time.Time) (_ *resumeRun, err error) {
	unlock, err := lockDir(dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	j, err := loadJournal(dir, now)
	if err != nil {
		return nil, err
	}
	j.unlock = unlock
	if j.st.Finished {
		return nil, fmt.Errorf("the run in %s finished; there is nothing to resume", dir)
	}

	host := factsOf(probeHost())
	refuse, changes := hostChanges(j.st.Host, host)
	if len(refuse) > 0 {
		return nil, fmt.Errorf("this is not the machine the soak started on: %s. A soak continued across that "+
			"would be one verdict about two machines; start a new run instead", strings.Join(refuse, "; "))
	}

	note, err := prepareResume(dir, j)
	if err != nil {
		return nil, err
	}
	note.HostChanges = changes
	rebooted := false
	if n := len(j.st.Sessions); n > 0 {
		was, is := j.st.Sessions[n-1].BootID, bootID()
		rebooted = was != "" && is != "" && was != is
	}
	note.Rebooted = rebooted
	cause := j.interruptionCause(rebooted)
	note.After = cause
	return &resumeRun{dir: dir, j: j, note: note, host: host, cause: cause,
		from: fmt.Sprintf("session %d", len(j.st.Sessions))}, nil
}

// openFreshJournal starts a run's journal and its first session.
func openFreshJournal(dir string, p localrun.Plan, id *RunIdentity, node string, args []string, maxInterruptions int32) (*fileJournal, error) {
	digest, err := planDigest(p)
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	host := factsOf(probeHost())
	j, err := newJournal(dir, journalState{
		RunUID:           id.run.UID,
		Node:             node,
		Fingerprint:      id.fingerprint,
		Host:             host,
		Cwd:              cwd,
		Args:             withoutDetach(args),
		PlanDigest:       digest,
		MaxInterruptions: maxInterruptions,
		StartedAt:        time.Now().UTC(),
	}, time.Now)
	if err != nil {
		return nil, err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return nil, err
	}
	j.unlock = unlock
	if err := j.startSession(host, nil); err != nil {
		unlock()
		return nil, err
	}
	return j, nil
}

// runIdentityOf is the identity a journal recorded, so every session's
// envelopes are about the one run.
func runIdentityOf(node, uid string, fp map[string]string) *RunIdentity {
	return &RunIdentity{run: contract.RunRef{Namespace: "local", Name: node, UID: uid}, fingerprint: fp}
}

// stopReason names what stopped a session, for the journal.
func stopReason() string { return "by SIGINT or SIGTERM" }

// ─── Detaching ───────────────────────────────────────────────────────────────

// detachedEnv marks the background copy of a detached run, so it does not
// detach again.
const detachedEnv = "BURNIN_DETACHED"

// detachCommand builds the background process; a variable for tests.
var detachCommand = func(args []string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.Command(exe, args...), nil
}

// detachWait is how long the foreground waits to see the background run take
// hold before reporting it started.
var detachWait = 10 * time.Second

// startDetached runs args as a burnin process in a session of its own — no
// controlling terminal, stdin from /dev/null, output to a log — so a dropped
// SSH connection cannot reach it. It returns once the background run has
// opened its session in the journal (or has run for a few seconds, for a run
// that keeps none), and fails when the background run exits first.
func startDetached(args []string, resultsDir, logPath string) error {
	if logPath == "" {
		logPath = filepath.Clean(resultsDir) + ".log"
	}
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return exitWith(exitError, fmt.Errorf("opening the log: %w", err))
	}
	defer func() { _ = logf.Close() }()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return exitWith(exitError, err)
	}
	defer func() { _ = devnull.Close() }()

	cmd, err := detachCommand(args)
	if err != nil {
		return exitWith(exitError, err)
	}
	cmd.Env = append(cmd.Environ(), detachedEnv+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	cmd.SysProcAttr = newSession()
	if err := cmd.Start(); err != nil {
		return exitWith(exitError, fmt.Errorf("starting the background run: %w", err))
	}
	pid := cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	var once sync.Once
	ready := make(chan struct{})
	go func() {
		for deadline := time.Now().Add(detachWait); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if j, err := loadJournal(resultsDir, time.Now); err == nil {
				for _, s := range j.st.Sessions {
					if s.PID == pid && s.End == "" {
						once.Do(func() { close(ready) })
						return
					}
				}
			}
		}
		once.Do(func() { close(ready) })
	}()

	select {
	case err := <-exited:
		code := exitError
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			code = ee.ExitCode()
		}
		return exitWith(code, fmt.Errorf("the background run exited before it got going; its output is in %s", logPath))
	case <-ready:
	}
	fmt.Printf("burnin: running in the background as pid %d\n", pid)
	fmt.Printf("  output:   %s\n", logPath)
	fmt.Printf("  results:  %s\n", resultsDir)
	fmt.Printf("  stop it:  kill %d   (the run stops its container and can be resumed)\n", pid)
	fmt.Printf("  after a reboot or a crash:  burnin resume %s\n", resultsDir)
	return nil
}

// withoutDetach is args with --detach and --log removed, for the copy that
// runs in the background and for the journal.
func withoutDetach(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		name := strings.TrimLeft(a, "-")
		if a == name || a == "--" {
			out = append(out, a)
			continue
		}
		base, _, hasValue := strings.Cut(name, "=")
		switch base {
		case "detach":
			continue
		case "log":
			if !hasValue {
				i++
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

// createWindow is how long after an in-flight attempt started a resume waits
// before looking for its container again; a variable so a test can shorten it.
var createWindow = localrun.CreateWindow

// sweepRunContainers stops every container labelled with the run before the
// resumed run starts anything, including one a killed session's runtime client
// created after the first look (#1011), and records what it found in note.
func sweepRunContainers(ctx context.Context, rt localrun.RunContainers, j *fileJournal, note *resumeNote) {
	var last time.Time
	if f := j.st.InFlight; f != nil {
		last = f.StartedAt
	}
	// A stage's members are in flight together; the latest of them to start
	// sets the wait, since its runtime client is the last that could still be
	// creating a container.
	for _, f := range j.st.StageInFlight {
		if f.StartedAt.After(last) {
			last = f.StartedAt
		}
	}
	if !last.IsZero() {
		if wait := createWindow - time.Since(last); wait > 0 {
			fmt.Fprintf(os.Stderr, "burnin: waiting %s for any container the last session's runtime is still creating\n",
				wait.Round(time.Second))
		}
	}
	s := localrun.SweepRun(ctx, rt, j.st.RunUID, last, createWindow, time.Now)
	for _, o := range s.Orphans {
		warn("a container the last session's runtime created after this resume first looked was found and stopped "+
			"before resumed work started: %s", o)
	}
	for _, e := range s.Errors {
		warn("this run's leftover containers could not be listed, so one may still be running: %s", e)
	}
	if s.Unconfirmed {
		warn("a container of this run may still be running beside the resumed run; see the session's runContainers")
	}
	if !s.Empty() {
		note.RunContainers = &s
	}
}
