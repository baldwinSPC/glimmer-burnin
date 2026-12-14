// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// The black-box half of the conformance suite: each Go runner's REAL binary,
// built from this tree, run with nothing but what a case injects.
//
// The environment is empty apart from the case's own variables and a PATH
// holding only the fakes the case wrote, so "tool not found" is literally
// true, and a runner that quietly falls back to some host binary or default
// path shows up as a host-dependent result rather than passing by accident.
// The output is judged by pkg/runner.Parse — the operator's own parser — so
// what is asserted is what a reconciler would have stored.

// execCase is one black-box run.
type execCase struct {
	id   caseID
	name string

	// env is the process environment beyond PATH. "{dir}" expands to the
	// case's scratch directory and "{bin}" to the directory on PATH.
	env map[string]string
	// setup writes fakes into the case's scratch directory before the run.
	setup func(t *testing.T, c *caseDirs)
	// during runs concurrently with the runner, e.g. to append a fault to a
	// kernel log or deliver a signal mid-window.
	during func(c *caseDirs, p *os.Process)

	// onlyGOOS restricts a case whose outcome depends on the host's own /proc.
	onlyGOOS string
	// requireAbsent lists host paths (globs) the runner reads with no override.
	// The case is meaningful only where none of them exist; on a host that has
	// one — a developer's GPU box — it skips and says why.
	requireAbsent []string

	want   runner.Verdict
	marker string // regexp that must match a line of stdout

	absent       []string          // printed keys that must carry no value
	unmeasurable []string          // printed keys that must be declared n/a
	values       map[string]string // printed key → exact value

	// progress says the runner printed progress snapshots before it was
	// ended, by design (the soak engines). Their keys may then appear in the
	// Error result's Partial, never in its Metrics. Every other Error case
	// holds the runner to printing no measurand at all.
	progress bool

	// knownViolation records a case the runner does NOT yet conform to. The
	// case still runs; its failures are logged rather than failed, and the
	// moment it conforms the test fails asking for this to be deleted — so
	// the list can only shrink.
	knownViolation string
}

type caseDirs struct {
	dir string // scratch, also {dir}
	bin string // the only directory on PATH, also {bin}
	// vars are further "{name}" expansions a setup defines for env, e.g. the
	// port of a listener it opened.
	vars map[string]string
	// exited is closed once the runner has exited (the host harness sets it).
	exited <-chan struct{}
}

// canary is hostile text a fake puts into what a runner may echo: a line
// break followed by a key line and a skip marker. A runner that copies tool
// output to stdout without sanitize() lets the tool forge a measurement or
// declare a skip on its behalf; judge fails any run whose stdout carries
// either as a line of its own.
const (
	canaryKey    = "conformance_canary"
	canaryMarker = "CONFORMANCE_CANARY_SKIP"
	canary       = "\n" + canaryKey + "=0\n" + canaryMarker + ": forged by a fake tool\n"
)

// script writes an executable /bin/sh fake into the PATH directory. The fakes
// run with PATH holding only their siblings, so they call the few system
// tools they need by absolute path.
func (c *caseDirs) script(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(c.bin, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func (c *caseDirs) file(t *testing.T, rel, body string) string {
	t.Helper()
	p := filepath.Join(c.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (c *caseDirs) mkdir(t *testing.T, rel string) string {
	t.Helper()
	p := filepath.Join(c.dir, rel)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// signalAfter delivers sig to the runner once d has passed — long enough for
// it to be inside its window, never long enough for it to have finished.
func signalAfter(d time.Duration, sig os.Signal) func(*caseDirs, *os.Process) {
	return func(_ *caseDirs, p *os.Process) {
		time.Sleep(d)
		_ = p.Signal(sig)
	}
}

// runDeadline bounds one black-box run. Every case is designed to end in
// seconds; one that does not has hung, and a hung runner is itself a finding.
const runDeadline = 90 * time.Second

func TestRunnerConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs every Go runner; skipped under -short")
	}
	// A row gated to one OS is skipped everywhere else, so on its own OS it
	// must actually run: if every such row were skipped there too (a gate
	// that never matches, a setup that always skips), CI would pass without
	// judging any of them. Runs after every parallel subtest has finished.
	declared := 0
	for _, e := range conformanceMatrix {
		for _, c := range e.exec {
			if c.onlyGOOS == runtime.GOOS {
				declared++
			}
		}
	}
	t.Cleanup(func() {
		if declared > 0 && onlyGOOSRan.Load() == 0 && !t.Failed() {
			t.Errorf("%d conformance rows run only on %s, and none of them ran here", declared, runtime.GOOS)
		}
	})
	for _, dir := range sortedMatrixKeys() {
		entry := conformanceMatrix[dir]
		if len(entry.exec) == 0 {
			continue
		}
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			bin := buildRunner(t, dir)
			for _, c := range entry.exec {
				t.Run(string(c.id)+"/"+c.name, func(t *testing.T) {
					t.Parallel()
					runCase(t, dir, bin, entry, c)
				})
			}
		})
	}
}

// onlyGOOSRan counts the OS-gated rows that got past every skip on this host.
var onlyGOOSRan atomic.Int64

func runCase(t *testing.T, kind, bin string, entry conformance, c execCase) {
	if c.onlyGOOS != "" && runtime.GOOS != c.onlyGOOS {
		t.Skipf("this case reads the host's own %s state; it runs on %s only", c.onlyGOOS, c.onlyGOOS)
	}
	for _, pattern := range c.requireAbsent {
		if m, _ := filepath.Glob(pattern); len(m) > 0 {
			t.Skipf("the runner reads %s with no override and this host has one (%s), so the case "+
				"cannot inject its absence here; it runs on a host without that device", pattern, m[0])
		}
	}

	if c.onlyGOOS != "" {
		onlyGOOSRan.Add(1)
	}

	dirs := &caseDirs{dir: t.TempDir()}
	dirs.bin = filepath.Join(dirs.dir, "bin")
	if err := os.Mkdir(dirs.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if c.setup != nil {
		c.setup(t, dirs)
	}

	pairs := []string{"{dir}", dirs.dir, "{bin}", dirs.bin}
	for k, v := range dirs.vars {
		pairs = append(pairs, "{"+k+"}", v)
	}
	expand := strings.NewReplacer(pairs...)
	env := []string{"PATH=" + dirs.bin, "HOME=" + dirs.dir, "TMPDIR=" + dirs.dir}
	for k, v := range c.env {
		env = append(env, k+"="+expand.Replace(v))
	}

	stdoutPath := filepath.Join(dirs.dir, "stdout")
	stderrPath := filepath.Join(dirs.dir, "stderr")
	// Files, not pipes: a fake the runner orphaned (a SIGTERM case kills the
	// runner, not its child) would otherwise hold a pipe open and stall Wait.
	so, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatal(err)
	}
	se, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Env = env
	cmd.Dir = dirs.dir
	cmd.Stdout, cmd.Stderr = so, se
	cmd.SysProcAttr = newProcessGroup()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killProcessGroup(cmd.Process.Pid) })
	if c.during != nil {
		go c.during(dirs, cmd.Process)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(runDeadline):
		killProcessGroup(cmd.Process.Pid)
		<-done
		t.Fatalf("the runner did not finish within %s — a hung runner is unjudged hardware held hostage "+
			"until the kubelet's SIGKILL, which publishes nothing", runDeadline)
	}
	_ = so.Close()
	_ = se.Close()

	outBytes, _ := os.ReadFile(stdoutPath)
	errBytes, _ := os.ReadFile(stderrPath)
	stdout := string(outBytes)
	code := cmd.ProcessState.ExitCode() // -1 when a signal ended it

	problems := judge(kind, stdout, code, entry, c)
	report := fmt.Sprintf("exit %d\n--- stdout ---\n%s--- stderr (head) ---\n%s", code, stdout, head(string(errBytes), 1500))
	switch {
	case c.knownViolation != "" && len(problems) == 0:
		t.Errorf("this case now CONFORMS — delete its knownViolation (%q) so the matrix stops excusing it.\n%s",
			c.knownViolation, report)
	case c.knownViolation != "":
		t.Logf("KNOWN VIOLATION (%s):\n  - %s\n%s", c.knownViolation, strings.Join(problems, "\n  - "), report)
	case len(problems) > 0:
		t.Errorf("does not conform to the runner contract:\n  - %s\n%s", strings.Join(problems, "\n  - "), report)
	default:
		t.Logf("%s", report)
	}
}

// judge applies the runner contract to one run and lists every breach:
//
//   - the exit code is one a runner writes deliberately (0–3), and exit 2
//     carries a *_SKIP marker;
//   - the verdict, as pkg/runner.Parse reads it, is the case's;
//   - a Skip or Error run gives no measurand a value, and declares none n/a:
//     n/a is only for what the part was asked and positively said it lacks;
//   - a key the case leaves unread is omitted, and a gate on it fails closed
//     under every applicability, through pkg/verdict.Evaluate; a key the case
//     makes positively unmeasurable is n/a, and a gate on it is not satisfied;
//   - nothing a fake tool printed (the canary) reaches stdout as a line of
//     its own, so tool output cannot forge a key or a skip.
func judge(kind, stdout string, code int, entry conformance, c execCase) []string {
	var problems []string
	res := runner.Parse(kind, stdout, code)

	if code == 2 && !runner.DeclaresSkip(stdout) {
		problems = append(problems, "exit 2 with no *_SKIP marker: the contract reads that as a crash (Error), "+
			"never as a skip")
	}
	if code > 3 {
		problems = append(problems, fmt.Sprintf("exit %d is not a code a runner writes deliberately (0 pass, "+
			"1 fail, 2 skip, 3 error)", code))
	}
	if res.Verdict != c.want {
		problems = append(problems, fmt.Sprintf("verdict %s, want %s", res.Verdict, c.want))
	}
	if c.id == caseSIGTERM && (res.Verdict == runner.VerdictPass || res.Verdict == runner.VerdictFail ||
		res.Verdict == runner.VerdictSkip) {
		problems = append(problems, fmt.Sprintf("a run cut short by SIGTERM reported %s; an interrupted "+
			"measurement is unjudged (Error)", res.Verdict))
	}
	if c.marker != "" && !regexp.MustCompile(`(?m)`+c.marker).MatchString(stdout) {
		problems = append(problems, fmt.Sprintf("no stdout line matches the marker %q", c.marker))
	}
	if len(res.InvalidNames) > 0 {
		problems = append(problems, fmt.Sprintf("keys that normalise to illegal metric names: %v", res.InvalidNames))
	}

	// Every Skip or Error case in the matrix is built so that NOTHING could be
	// measured — no tool, no device, no document, a run cut short — so any
	// measurand carrying a value is one the runner did not measure. (A runner
	// may legitimately report evidence it DID gather on an Error; a case that
	// injects such a run belongs in the delegated tests, not here.)
	//
	// Parse keeps an Error's lines out of Metrics (in Partial), so the runner
	// itself is held to its printed lines here: only a case whose runner
	// prints progress snapshots by design may have them, and then only in
	// Partial, which is what the Metrics check catches.
	measuredNothing := res.Verdict == runner.VerdictSkip || res.Verdict == runner.VerdictError
	if measuredNothing {
		printed := res.Printed()
		if c.progress {
			printed = res.Metrics
		}
		for _, k := range entry.measurands {
			name := canonical(kind, k)
			if v, ok := printed[name]; ok {
				problems = append(problems, fmt.Sprintf("%s=%s on a %s run: nothing was measured, so a "+
					"measurand must be omitted (or n/a where the part cannot produce it), never given a value",
					k, v, res.Verdict))
			}
		}
	}
	// n/a is a declaration the runner may make only when it LOOKED and the
	// part answered that it has no such quantity. A run that measured nothing
	// looked at nothing, so a measurand declared n/a there turns a gate marked
	// RequiredIfMeasurable from a failure into "not evaluated" on no evidence.
	if measuredNothing {
		for _, k := range entry.measurands {
			if res.Unmeasurable[canonical(kind, k)] {
				problems = append(problems, fmt.Sprintf("%s=n/a on a %s run: nothing was looked at, so "+
					"nothing was positively established to be unmeasurable — omit it", k, res.Verdict))
			}
		}
	}
	// An absent key must not have been printed at all, whatever the verdict
	// (Parse keeps an Error's lines in Partial), except in a snapshotting
	// case, where it must only stay out of Metrics.
	absentIn := res.Printed()
	if c.progress {
		absentIn = res.Metrics
	}
	for _, k := range c.absent {
		name := canonical(kind, k)
		if v, ok := absentIn[name]; ok {
			problems = append(problems, fmt.Sprintf("%s=%s was emitted, but this case leaves it unread — "+
				"an unread counter is omitted, never a number", k, v))
		}
		if res.Unmeasurable[name] {
			problems = append(problems, fmt.Sprintf("%s was declared n/a, but this case leaves it unread — "+
				"n/a says the part has no such counter, which nobody established", k))
		}
		problems = append(problems, gateProblems(name, res, false)...)
	}
	for _, k := range c.unmeasurable {
		name := canonical(kind, k)
		if !res.Unmeasurable[name] {
			problems = append(problems, fmt.Sprintf("%s should be declared n/a", k))
			continue
		}
		problems = append(problems, gateProblems(name, res, true)...)
	}
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, canaryKey+"=") || strings.HasPrefix(line, canaryMarker) {
			problems = append(problems, fmt.Sprintf("stdout carries the line %q, which a fake tool wrote: "+
				"the runner echoed tool output without sanitize(), so a tool can forge a key or a skip", line))
		}
	}
	for k, want := range c.values {
		got, ok := res.Printed()[canonical(kind, k)]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s is missing, want %s", k, want))
		} else if got != want {
			problems = append(problems, fmt.Sprintf("%s=%s, want %s", k, got, want))
		}
	}
	return problems
}

// gateProblems puts one metric of a run through the operator's own threshold
// evaluator, so what is asserted is the verdict a gate on it would reach, not
// only what the runner printed. A metric the run left unread must fail a gate
// under every applicability: absence is not a declaration. One the runner
// declared n/a must fail a Required gate and leave a RequiredIfMeasurable one
// not evaluated — never satisfied.
func gateProblems(name string, res runner.Result, declaredNA bool) []string {
	var problems []string
	for _, app := range []contract.Applicability{contract.Required, contract.RequiredIfMeasurable} {
		th := contract.Threshold{Metric: name, Comparison: contract.GTE, Value: "0", Applicability: app}
		out := verdict.Evaluate(res.Metrics, res.Unmeasurable, []contract.Threshold{th})
		switch {
		case declaredNA && app == contract.RequiredIfMeasurable:
			if len(out.NotEvaluated) != 1 || len(out.Violations) != 0 {
				problems = append(problems, fmt.Sprintf("a %s gate on %s, declared n/a, should be not "+
					"evaluated: %+v", app, name, out))
			}
		case len(out.Violations) != 1:
			problems = append(problems, fmt.Sprintf("a %s gate on %s, which this run did not measure, "+
				"did not fail closed: %+v", app, name, out))
		case !declaredNA && out.Violations[0].Kind != verdict.KindNotReported:
			problems = append(problems, fmt.Sprintf("a %s gate on the unread %s failed as %s, want %s",
				app, name, out.Violations[0].Kind, verdict.KindNotReported))
		}
	}
	return problems
}

// canonical maps a printed key to the name pkg/runner stores it under.
func canonical(kind, printed string) string {
	for name := range runner.Parse(kind, printed+"=1", 0).Metrics {
		return name
	}
	return printed
}

func head(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…\n"
}

var (
	buildDir  string
	buildMu   sync.Mutex
	buildOnce = map[string]*buildResult{}
)

type buildResult struct {
	once sync.Once
	path string
	err  error
	out  []byte
}

// buildRunner compiles runners/<dir> once per test binary.
func buildRunner(t *testing.T, dir string) string {
	t.Helper()
	buildMu.Lock()
	if buildDir == "" {
		d, err := os.MkdirTemp("", "runner-conformance-")
		if err != nil {
			buildMu.Unlock()
			t.Fatal(err)
		}
		buildDir = d
	}
	b := buildOnce[dir]
	if b == nil {
		b = &buildResult{}
		buildOnce[dir] = b
	}
	buildMu.Unlock()

	b.once.Do(func() {
		b.path = filepath.Join(buildDir, dir)
		cmd := exec.Command("go", "build", "-o", b.path, "./"+dir)
		b.out, b.err = cmd.CombinedOutput()
	})
	if b.err != nil {
		t.Fatalf("building runners/%s: %v\n%s", dir, b.err, b.out)
	}
	return b.path
}

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}
