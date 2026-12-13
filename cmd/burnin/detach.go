package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ─── Detaching ───────────────────────────────────────────────────────────────
//
// setsid takes a process out of its terminal and its process group, and that
// is all it does. Under systemd every login, SSH session and tmux pane lives in
// a scope, and when the scope is stopped — the pane closes, the session logs
// out — systemd SIGKILLs every process in its cgroup, setsid or not (#1155). A
// soak "detached" that way died 16 s after its launcher returned, and nothing
// said so. So where systemd is PID 1 a detached session is started as a
// transient unit of its own, outside the launcher's scope.

const (
	// detachedEnv marks the background copy of a detached run, so it does not
	// detach again.
	detachedEnv = "BURNIN_DETACHED"
	// detachedUIDEnv carries the run id the launcher minted, so a fresh run's
	// unit can be named after the run before the run exists.
	detachedUIDEnv = "BURNIN_DETACHED_RUN_UID"
	// detachedUnitEnv names the systemd unit a detached session runs in, for
	// the journal and "burnin status".
	detachedUnitEnv = "BURNIN_DETACHED_UNIT"
)

// detachCommand builds the background process for the setsid path; a
// variable for tests.
var detachCommand = func(args []string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.Command(exe, args...), nil
}

// The seams the systemd path goes through, so a test can stand in for systemd.
var (
	// systemdBooted is sd_booted(3): systemd is PID 1 exactly when this
	// directory exists.
	systemdBooted = func() bool {
		fi, err := os.Lstat("/run/systemd/system")
		return err == nil && fi.IsDir()
	}
	lookSystemdRun = func() (string, error) { return exec.LookPath("systemd-run") }
	burninExe      = os.Executable
	geteuid        = os.Geteuid
	// execOutput runs a systemd tool and returns what it printed.
	execOutput = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}
	// lingerEnabled says whether systemd keeps this user's manager running
	// after their last session ends.
	lingerEnabled = func() (name string, on bool) {
		u, err := user.Current()
		if err != nil {
			return "", false
		}
		_, err = os.Stat(filepath.Join("/var/lib/systemd/linger", u.Username))
		return u.Username, err == nil
	}
)

// forwardedEnv are the variables a unit is started with besides burnin's own.
// A unit starts with systemd's environment, not the caller's, and every
// variable passed is readable by any user through "systemctl show", so the
// list is the few a run needs to find its runtime — never a credential.
var forwardedEnv = []string{"PATH", "HOME", "BURNIN_LABEL_DOMAIN",
	"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "CONTAINER_HOST"}

// detachWait is how long the foreground waits to see the background run take
// hold before reporting it started.
var detachWait = 10 * time.Second

// launched is a background session that has been started.
type launched struct {
	// pid is the setsid child's; a unit's is learned from the journal.
	pid int
	// exited reports the setsid child's exit; nil for a unit.
	exited chan error
	// unit and user name a systemd unit, and whether it is in the user's
	// manager rather than the system's.
	unit string
	user bool
}

// systemctl is the command line that manages l's unit, for the operator.
func (l *launched) systemctl(verb string) string {
	if l.user {
		return "systemctl --user " + verb + " " + l.unit
	}
	return "systemctl " + verb + " " + l.unit
}

// active asks systemd whether the unit is still up. A question systemd cannot
// answer is not taken as a death.
func (l *launched) active() bool {
	args := []string{"show", "--property=ActiveState", "--value", l.unit}
	if l.user {
		args = append([]string{"--user"}, args...)
	}
	out, err := execOutput("systemctl", args...)
	if err != nil {
		return true
	}
	switch strings.TrimSpace(string(out)) {
	case "inactive", "failed", "deactivating":
		return false
	}
	return true
}

// mainPID is the unit's main process, or 0.
func (l *launched) mainPID() int {
	args := []string{"show", "--property=MainPID", "--value", l.unit}
	if l.user {
		args = append([]string{"--user"}, args...)
	}
	out, err := execOutput("systemctl", args...)
	if err != nil {
		return 0
	}
	var pid int
	_, _ = fmt.Sscan(strings.TrimSpace(string(out)), &pid)
	return pid
}

// startDetached runs args as a burnin process the launching session cannot
// take down with it: in a transient systemd unit where systemd is PID 1, or
// else in a session of its own (no controlling terminal, stdin from
// /dev/null). Output goes to a log either way. It returns once the background
// run has opened its session in the journal (or has run for a few seconds, for
// a run that keeps none), and fails when the background run exits first.
func startDetached(args []string, resultsDir, logPath string) error {
	if logPath == "" {
		logPath = filepath.Clean(resultsDir) + ".log"
	}
	logPath, err := filepath.Abs(logPath)
	if err != nil {
		return exitWith(exitError, err)
	}
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return exitWith(exitError, fmt.Errorf("opening the log: %w", err))
	}
	defer func() { _ = logf.Close() }()

	// A resume continues a run whose id the journal holds; a fresh run's is
	// minted here, so its unit can carry it.
	uid, before := "", 0
	if j, err := loadJournal(resultsDir, time.Now); err == nil {
		uid, before = j.st.RunUID, len(j.st.Sessions)
	}
	if uid == "" {
		if uid, err = mintUID(); err != nil {
			return exitWith(exitError, err)
		}
	}
	// The id names the unit, so it must be what mintUID makes: a tampered
	// journal's is refused, not handed to systemd-run.
	if !runUIDPattern.MatchString(uid) {
		return exitWith(exitError, fmt.Errorf("the journal in %s holds a run id (%q) that is not one burnin minted; "+
			"it will not name a systemd unit after it", resultsDir, uid))
	}
	env := []string{detachedEnv + "=1", detachedUIDEnv + "=" + uid}

	var l *launched
	if systemdBooted() {
		l, err = launchUnit(args, uid, logPath, env)
	} else {
		l, err = launchSetsid(args, logf, env)
	}
	if err != nil {
		return exitWith(exitError, err)
	}

	pid := l.pid
	for deadline := time.Now().Add(detachWait); ; time.Sleep(50 * time.Millisecond) {
		if j, err := loadJournal(resultsDir, time.Now); err == nil && len(j.st.Sessions) > before {
			if s := j.st.Sessions[len(j.st.Sessions)-1]; s.End == "" && (l.unit != "" || s.PID == l.pid) {
				pid = s.PID
				break
			}
		}
		if l.exited != nil {
			select {
			case err := <-l.exited:
				code := exitError
				var ee *exec.ExitError
				if errors.As(err, &ee) && ee.ExitCode() > 0 {
					code = ee.ExitCode()
				}
				return exitWith(code, fmt.Errorf("the background run exited before it got going; its output is in %s", logPath))
			default:
			}
		} else if !l.active() {
			return exitWith(exitError, fmt.Errorf("the background run in %s exited before it got going; its output is in %s",
				l.unit, logPath))
		}
		if time.Now().After(deadline) {
			if l.unit != "" {
				pid = l.mainPID()
			}
			break
		}
	}

	if l.unit != "" {
		fmt.Printf("burnin: running in the background as pid %d, in systemd unit %s\n", pid, l.unit)
	} else {
		fmt.Printf("burnin: running in the background as pid %d\n", pid)
	}
	fmt.Printf("  output:   %s\n", logPath)
	fmt.Printf("  results:  %s\n", resultsDir)
	fmt.Printf("  follow:   tail -f %s\n", logPath)
	fmt.Printf("  status:   burnin status %s\n", resultsDir)
	if l.unit != "" {
		fmt.Printf("            %s\n", l.systemctl("status"))
		fmt.Printf("  stop it:  %s   (the run stops its container and can be resumed)\n", l.systemctl("stop"))
	} else {
		fmt.Printf("  stop it:  kill %d   (the run stops its container and can be resumed)\n", pid)
	}
	fmt.Printf("  after a reboot or a crash:  burnin resume %s\n", resultsDir)
	return nil
}

// launchSetsid starts the background run in a session of its own. That frees
// it from the terminal, and from nothing else: see the note at the top.
func launchSetsid(args []string, logf *os.File, env []string) (*launched, error) {
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	defer func() { _ = devnull.Close() }()
	cmd, err := detachCommand(args)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	cmd.SysProcAttr = newSession()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the background run: %w", err)
	}
	l := &launched{pid: cmd.Process.Pid, exited: make(chan error, 1)}
	go func() { l.exited <- cmd.Wait() }()
	return l, nil
}

// launchUnit starts the background run as a transient systemd service named
// after the run: a system unit for root, else one in the user's own manager.
// --collect unloads it once it ends, however it ends, so a resume can use the
// name again.
func launchUnit(args []string, uid, logPath string, env []string) (*launched, error) {
	sr, err := lookSystemdRun()
	if err != nil {
		return nil, fmt.Errorf("systemd runs this machine but systemd-run was not found (%v); a run started in this "+
			"session's scope would die with it, so it is not started", err)
	}
	exe, err := burninExe()
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(logPath, "\n\x00") {
		return nil, fmt.Errorf("the log path %q holds a newline or NUL, which a systemd unit property cannot carry", logPath)
	}
	l := &launched{unit: "burnin-" + uid + ".service", user: geteuid() != 0}
	var a []string
	if l.user {
		a = append(a, "--user")
	}
	a = append(a, "--unit="+l.unit, "--collect", "--quiet", "--same-dir",
		"--property=StandardInput=null",
		"--property=StandardOutput=append:"+logPath,
		"--property=StandardError=append:"+logPath,
		// SIGTERM to burnin alone, as "kill PID" sends it: burnin stops its
		// container, and only what is left after it exits is killed.
		"--property=KillMode=mixed")
	for _, e := range append(env, detachedUnitEnv+"="+l.unit) {
		a = append(a, "--setenv="+e)
	}
	for _, k := range forwardedEnv {
		if v, ok := os.LookupEnv(k); ok {
			if strings.ContainsAny(v, "\n\x00") {
				return nil, fmt.Errorf("%s holds a newline or NUL, which a systemd unit's environment cannot carry; "+
					"fix it before starting a detached run", k)
			}
			a = append(a, "--setenv="+k+"="+v)
		}
	}
	a = append(a, "--", exe)
	a = append(a, args...)
	if out, err := execOutput(sr, a...); err != nil {
		return nil, fmt.Errorf("systemd-run could not start %s: %v: %s", l.unit, err, strings.TrimSpace(string(out)))
	}
	if l.user {
		if name, on := lingerEnabled(); !on {
			if name == "" {
				name = "$USER"
			}
			warn("%s runs in your user's systemd manager, which systemd stops when your last session logs out, "+
				"and the run with it. Keep it running with `loginctl enable-linger %s`, or start the run as root", l.unit, name)
		}
	}
	return l, nil
}

// runUIDPattern is what mintUID makes.
var runUIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// detachedRunUID is the run id a detaching launcher minted for this fresh
// run, or "" when this process was not started that way.
func detachedRunUID() string {
	if os.Getenv(detachedEnv) == "" {
		return ""
	}
	if uid := os.Getenv(detachedUIDEnv); runUIDPattern.MatchString(uid) {
		return uid
	}
	return ""
}

// detachedUnit is the systemd unit this detached session runs in, or "".
func detachedUnit() string {
	if os.Getenv(detachedEnv) == "" {
		return ""
	}
	return os.Getenv(detachedUnitEnv)
}
