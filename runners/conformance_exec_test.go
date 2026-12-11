// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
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

	// knownViolation records a case the runner does NOT yet conform to. The
	// case still runs; its failures are logged rather than failed, and the
	// moment it conforms the test fails asking for this to be deleted — so
	// the list can only shrink.
	knownViolation string
}

type caseDirs struct {
	dir string // scratch, also {dir}
	bin string // the only directory on PATH, also {bin}
}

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

	dirs := &caseDirs{dir: t.TempDir()}
	dirs.bin = filepath.Join(dirs.dir, "bin")
	if err := os.Mkdir(dirs.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if c.setup != nil {
		c.setup(t, dirs)
	}

	expand := strings.NewReplacer("{dir}", dirs.dir, "{bin}", dirs.bin)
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

// judge applies the runner contract to one run and lists every breach.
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
	measuredNothing := res.Verdict == runner.VerdictSkip || res.Verdict == runner.VerdictError
	if measuredNothing {
		for _, k := range entry.measurands {
			name := canonical(kind, k)
			if v, ok := res.Metrics[name]; ok {
				problems = append(problems, fmt.Sprintf("%s=%s on a %s run: nothing was measured, so a "+
					"measurand must be omitted (or n/a where the part cannot produce it), never given a value",
					k, v, res.Verdict))
			}
		}
	}
	for _, k := range c.absent {
		if v, ok := res.Metrics[canonical(kind, k)]; ok {
			problems = append(problems, fmt.Sprintf("%s=%s was emitted, but this case leaves it unread — "+
				"an unread counter is omitted, never a number", k, v))
		}
	}
	for _, k := range c.unmeasurable {
		if !res.Unmeasurable[canonical(kind, k)] {
			problems = append(problems, fmt.Sprintf("%s should be declared n/a", k))
		}
	}
	for k, want := range c.values {
		got, ok := res.Metrics[canonical(kind, k)]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s is missing, want %s", k, want))
		} else if got != want {
			problems = append(problems, fmt.Sprintf("%s=%s, want %s", k, got, want))
		}
	}
	problems = append(problems, lineProblems(kind, stdout, code, res)...)
	return problems
}

// lineProblems checks the two output rules that concern whole lines
// (docs/runner-contract.md §2):
//
//   - no line outside an artifact fence is longer than pkg/runner.MaxLineBytes,
//     because the operator's log window keeps the end of the log and one
//     unbounded line pushes earlier metrics out of it;
//   - re-emitting every key=value line the run printed, as a runner that
//     repeats its identity keys with each snapshot does, changes nothing the
//     parser reports. The contract allows it, so it must be harmless on what
//     this runner actually prints.
func lineProblems(kind, stdout string, code int, res runner.Result) []string {
	var problems []string
	var keyLines []string
	inFence := false
	for i, line := range strings.Split(stdout, "\n") {
		trimmed := strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(trimmed, "-----BEGIN BURNIN ARTIFACT"):
			inFence = true
			continue
		case trimmed == "-----END BURNIN ARTIFACT-----":
			inFence = false
			continue
		case inFence:
			continue
		}
		if len(line)+1 > runner.MaxLineBytes {
			problems = append(problems, fmt.Sprintf("stdout line %d is %d bytes, over pkg/runner.MaxLineBytes "+
				"(%d): cap the value in the emit helper", i+1, len(line)+1, runner.MaxLineBytes))
		}
		if eq := strings.Index(trimmed, "="); eq > 0 && !strings.ContainsAny(trimmed[:eq], " \t") {
			keyLines = append(keyLines, trimmed)
		}
	}
	if len(keyLines) > 0 {
		again := runner.Parse(kind, stdout+"\n"+strings.Join(keyLines, "\n")+"\n", code)
		if again.Verdict != res.Verdict || again.Message != res.Message ||
			!reflect.DeepEqual(again.Metrics, res.Metrics) || !reflect.DeepEqual(again.Unmeasurable, res.Unmeasurable) {
			problems = append(problems, "re-emitting the keys this run printed changed the parsed result; "+
				"the contract lets a runner repeat its identity keys with every snapshot")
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

// The whole-line rules, on output written to exercise them.
func TestLineProblemsCatchesAnOverlongLineOutsideAFence(t *testing.T) {
	long := strings.Repeat("x", runner.MaxLineBytes)
	cases := map[string]int{
		"gpu_name=GB10\nMEMORY_BW_SKIP: none\n": 0,
		"gpu_name=" + long + "\n":               1,
		"MEMORY_BW_ERROR: " + long + "\n":       1,
		"-----BEGIN BURNIN ARTIFACT a.log text/plain-----\n" + long + "\n" +
			"-----END BURNIN ARTIFACT-----\nok=1\n": 0,
	}
	for out, want := range cases {
		res := runner.Parse("custom", out, 0)
		if got := lineProblems("custom", out, 0, res); len(got) != want {
			t.Errorf("%d problem(s) %v, want %d, for output of %d bytes", len(got), got, want, len(out))
		}
	}
}
