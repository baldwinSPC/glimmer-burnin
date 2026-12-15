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
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// EVERY C++/CUDA/HIP RUNNER, BUILT FOR THE HOST AND RUN AGAINST STAND-INS (#629, #771).
//
// soakharness_test.go showed that a CUDA runner's entry logic can be compiled
// as an ordinary host program from its REAL sources, with its kernel launches
// rewritten to calls that run nothing (rewriteDeviceSyntax) and the vendor
// runtime replaced by a host stand-in (hostshim_test.go). This file does the
// same for every other C++ runner, CUDA and HIP alike, and drives each through
// the faults its conformance row names:
//
//   - SIGTERM mid-window: the kubelet stopping the pod while the load runs;
//   - timeout: a kernel that never completes (CUDASHIM_HANG), ended by the
//     runner's own hang watch where it has one and otherwise by the
//     dispatcher's deadline — SIGTERM, then SIGKILL — as a pod would be;
//   - tool not found: the user-space driver library the runtime loads is
//     absent (CUDASHIM_DRIVER=missing), or a library the runner dlopens is;
//   - truncated or partial output: what the runner reads from the device or
//     the node stops part-way, or comes back short;
//   - the NVML and sysfs faults each runner's gates depend on.
//
// The source set is what the runner's Dockerfile copies — its own directory
// and each file it takes --from=common — laid out as the image's /src is.
//
// THE KERNELS DO NOTHING, so no case may PASS: TestCxxRunnersOnTheHost fails
// any case whose verdict is Pass, whatever the case expected. A case's run is
// judged by pkg/runner.Parse, the operator's own parser, with judge() from
// conformance_exec_test.go: a Skip or Error carries no measurand, n/a only
// where the part positively said so, every unread key fails a gate closed.
// The four interruption cases (SIGTERM, timeout, tool not found, truncated
// output) carry no measurand on a Fail either: nothing was measured.

const hostHarnessTest = "hostharness_test.go:TestCxxRunnersOnTheHost"

// hostRunner is one C++ runner image as the host harness builds it.
type hostRunner struct {
	dir, kind string
	// sources are the translation units, relative to the runner's directory;
	// the first holds main().
	sources []string
	// hip builds against the HIP stand-in; otherwise the CUDA one. plain
	// builds against neither (a CPU-only runner).
	hip, plain bool
	defines    []string
	// shimExtra is C++ appended to the stand-in runtime for API only this
	// runner uses (vendor libraries it links, builtins its kernels name). It
	// may only make the program COMPILE or answer as a device would: it must
	// never manufacture a measurement.
	shimExtra string
	// extraFiles are further headers written into the shim directory, by
	// include path (e.g. "cufile.h").
	extraFiles map[string]string
	link       []string
	// env applies to every case before the case's own.
	env   map[string]string
	cases []hostCase
}

// hostCase is one run of a hostRunner.
type hostCase struct {
	id   caseID
	name string
	// env beyond the runner's; "{dir}" expands to the case's scratch
	// directory, "{lib}" to the stand-in library directory, "{odirect}" to a
	// directory seen to take O_DIRECT I/O (hostharness_odirect_test.go).
	env   map[string]string
	setup func(t *testing.T, c *caseDirs)
	// noNVML leaves the stand-in libnvidia-ml.so.1 off the loader path.
	noNVML bool
	// during runs beside the runner (a signal mid-window, a fault appended to
	// a kernel log).
	during func(c *caseDirs, p *os.Process)
	// deadline is the dispatcher's: when the runner has not exited by then it
	// is sent SIGTERM, and SIGKILL 3s later, as a pod past its
	// activeDeadlineSeconds is. Zero means hostRunDeadline, past which the run
	// is a hung runner and the case fails.
	deadline time.Duration

	// want is the verdicts the case accepts. Never Pass.
	want   []runner.Verdict
	marker string // a regexp a stdout line must match
	// progress: see execCase.progress.
	progress bool
	absent   []string
	// positive are keys that must be printed with a value above zero, which an
	// Equal 0 gate then fails: the injected fault reaches the record.
	positive []string
	// check is a case's own assertions on the parsed record, beyond the
	// verdict and key rules every case gets.
	check func(res runner.Result) []string
}

// unsetEnv as a case's value removes the variable from the runner's
// environment.
const unsetEnv = "\x00unset"

// hostRunDeadline bounds a case with no deadline of its own.
const hostRunDeadline = 150 * time.Second

var hostRunners = map[string]*hostRunner{}

// registerHostRunner adds a runner to the harness and closes, in its
// conformance row, every gap one of its cases answers.
func registerHostRunner(r hostRunner, measurands ...string) {
	if _, dup := hostRunners[r.dir]; dup {
		panic("host harness: runners/" + r.dir + " registered twice")
	}
	rr := r
	hostRunners[r.dir] = &rr
	row := conformanceMatrix[r.dir]
	row.measurands = append(row.measurands, measurands...)
	conformanceMatrix[r.dir] = row
	seen := map[caseID]bool{}
	for _, c := range r.cases {
		if seen[c.id] {
			continue
		}
		seen[c.id] = true
		if isRequired(c.id) || contains(caseIDStrings(optionalCases), string(c.id)) {
			closeGap(r.dir, c.id, hostHarnessTest)
		}
	}
}

func isRequired(id caseID) bool {
	for _, r := range requiredCases {
		if r == id {
			return true
		}
	}
	return false
}

func caseIDStrings(ids []caseID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// interruptionCases are the cases in which nothing finished: whatever the
// verdict, no measurand may carry a value.
var interruptionCases = map[caseID]bool{
	caseSIGTERM: true, caseTimeout: true, caseToolNotFound: true, caseTruncatedOutput: true,
}

func TestCxxRunnersOnTheHost(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("the stand-in driver is loaded with dlopen through LD_LIBRARY_PATH or DYLD_LIBRARY_PATH; not on %s", runtime.GOOS)
	}
	if testing.Short() {
		t.Skip("builds every C++ runner for the host and runs each through its faults; not under -short")
	}
	cxx := compiler(t)
	lib := standInLibraries(t, cxx)

	dirs := make([]string, 0, len(hostRunners))
	for d := range hostRunners {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		r := *hostRunners[d]
		t.Run(r.dir, func(t *testing.T) {
			t.Parallel()
			bin := buildHostRunner(t, cxx, r)
			for _, c := range r.cases {
				t.Run(string(c.id)+": "+c.name, func(t *testing.T) {
					t.Parallel()
					runHostCase(t, r, bin, lib, c)
				})
			}
		})
	}
}

// standInLibraries builds the stand-in libnvidia-ml.so.1 into a directory of
// its own and returns it; "{lib}-empty" is a directory holding nothing.
func standInLibraries(t *testing.T, cxx string) string {
	t.Helper()
	work := t.TempDir()
	src := filepath.Join(work, "fake_nvml.cc")
	writeFile(t, src, fakeNVMLSource)
	lib := filepath.Join(work, "lib")
	buildCxx(t, cxx, nil, filepath.Join(lib, "libnvidia-ml.so.1"), "-shared", "-fPIC", src)
	if err := os.MkdirAll(lib+"-empty", 0o755); err != nil {
		t.Fatal(err)
	}
	return lib
}

func runHostCase(t *testing.T, r hostRunner, bin, lib string, c hostCase) {
	dirs := &caseDirs{dir: t.TempDir()}
	dirs.bin = filepath.Join(dirs.dir, "bin")
	if err := os.Mkdir(dirs.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dirs.dir, "kmsg"), "")
	if c.setup != nil {
		c.setup(t, dirs)
	}
	if wantsODirect(r.env, c.env) {
		if dirs.vars == nil {
			dirs.vars = map[string]string{}
		}
		dirs.vars["odirect"] = oDirectScratch(t)
	}
	libDir := lib
	if c.noNVML {
		libDir = lib + "-empty"
	}
	pairs := []string{"{dir}", dirs.dir, "{bin}", dirs.bin, "{lib}", libDir}
	for k, v := range dirs.vars {
		pairs = append(pairs, "{"+k+"}", v)
	}
	expand := strings.NewReplacer(pairs...)
	env := map[string]string{
		"LD_LIBRARY_PATH": libDir, "DYLD_LIBRARY_PATH": libDir,
		"PATH": dirs.bin + ":/usr/bin:/bin", "HOME": dirs.dir, "TMPDIR": dirs.dir,
		"BURNIN_DURATION_SECONDS": "5", "BURNIN_KMSG_PATH": "{dir}/kmsg",
		"CUDASHIM_COPY_MARK": "{dir}/" + copyMarkFile,
		"FAKE_NVML_BUSES":    soakBus,
	}
	if r.hip {
		env["BURNIN_RESOURCE_LIMITS"] = "amd.com/gpu=1"
	} else if !r.plain {
		env["BURNIN_RESOURCE_LIMITS"] = "nvidia.com/gpu=1"
	}
	for k, v := range r.env {
		env[k] = v
	}
	for k, v := range c.env {
		env[k] = v
	}
	cmd := exec.Command(bin)
	for k, v := range env {
		if v == unsetEnv {
			continue
		}
		cmd.Env = append(cmd.Env, k+"="+expand.Replace(v))
	}
	sort.Strings(cmd.Env)
	cmd.Dir = dirs.dir
	so, err := os.Create(filepath.Join(dirs.dir, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	se, err := os.Create(filepath.Join(dirs.dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	// stderr is read back through the file so that a case can wait on it
	// while the runner is still running (afterOutput).
	stderr := fileText(filepath.Join(dirs.dir, "stderr"))
	cmd.Stdout, cmd.Stderr = so, se
	cmd.SysProcAttr = newProcessGroup()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killProcessGroup(cmd.Process.Pid) })
	exited := make(chan struct{})
	dirs.exited = exited
	if c.during != nil {
		go c.during(dirs, cmd.Process)
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		close(exited)
		done <- err
	}()
	deadlineHit := false
	if c.deadline > 0 {
		select {
		case <-done:
		case <-time.After(c.deadline):
			deadlineHit = true
			_ = cmd.Process.Signal(sigterm)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				killProcessGroup(cmd.Process.Pid)
				<-done
			}
		}
	} else {
		select {
		case <-done:
		case <-time.After(hostRunDeadline):
			killProcessGroup(cmd.Process.Pid)
			<-done
			t.Fatalf("the runner did not finish within %s: a hung runner is unjudged hardware held until the "+
				"kubelet's SIGKILL\nstderr:\n%s", hostRunDeadline, head(stderr(), 3000))
		}
	}
	_ = so.Close()
	_ = se.Close()
	outBytes, _ := os.ReadFile(filepath.Join(dirs.dir, "stdout"))
	out := string(outBytes)
	code := cmd.ProcessState.ExitCode() // -1 when a signal ended it

	problems := c.judge(r, out, code)
	report := fmt.Sprintf("exit %d (deadline reached: %v)\n--- stdout ---\n%s--- stderr (head) ---\n%s",
		code, deadlineHit, head(out, 6000), head(stderr(), 3000))
	if len(problems) > 0 {
		t.Errorf("does not conform:\n  - %s\n%s", strings.Join(problems, "\n  - "), report)
	} else {
		t.Logf("%s", report)
	}
}

func (c hostCase) judge(r hostRunner, stdout string, code int) []string {
	res := runner.Parse(r.kind, stdout, code)
	var problems []string
	if res.Verdict == runner.VerdictPass {
		problems = append(problems, "the run PASSED: the harness's kernels do nothing, so a Pass is a verdict "+
			"about a device that never ran; every case must settle Fail or Error")
	}
	if len(c.want) == 0 {
		problems = append(problems, "the case accepts no verdict")
	}
	accepted := false
	for _, w := range c.want {
		if w == runner.VerdictPass {
			problems = append(problems, "the case accepts Pass, which the host harness can never mean")
		}
		accepted = accepted || res.Verdict == w
	}
	// judge() checks the one verdict it is given; hand it the one reached
	// when it is acceptable, so its other rules still apply.
	want := res.Verdict
	if !accepted {
		problems = append(problems, fmt.Sprintf("verdict %s, want one of %v", res.Verdict, c.want))
	}
	entry := conformanceMatrix[r.dir]
	problems = append(problems, judge(r.kind, stdout, code, entry, execCase{
		id: c.id, want: want, marker: c.marker, absent: c.absent, progress: c.progress,
	})...)
	if interruptionCases[c.id] && res.Verdict == runner.VerdictFail {
		for _, k := range entry.measurands {
			if v, ok := res.Metrics[canonical(r.kind, k)]; ok {
				problems = append(problems, fmt.Sprintf("%s=%s on a Fail from %q: the run did not finish, so "+
					"nothing it printed about the load was measured", k, v, c.id))
			}
		}
	}
	for _, k := range c.positive {
		name := canonical(r.kind, k)
		v, ok := res.Metrics[name]
		f, err := strconv.ParseFloat(v, 64)
		if !ok || err != nil || f <= 0 {
			problems = append(problems, k+"="+v+", want a count above zero: the injected fault must reach the record")
			continue
		}
		th := contract.Threshold{Metric: name, Comparison: contract.EQ, Value: "0"}
		if out := verdict.Evaluate(res.Metrics, res.Unmeasurable, []contract.Threshold{th}); len(out.Violations) != 1 {
			problems = append(problems, "a gate of "+name+" Equal 0 was satisfied by "+v)
		}
	}
	if c.check != nil {
		problems = append(problems, c.check(res)...)
	}
	return problems
}

var (
	hostBuildMu sync.Mutex
	hostBuilds  = map[string]*buildResult{}
)

// buildHostRunner compiles a runner's sources as a host program: the files its
// Dockerfile copies, laid out as its /src, each rewritten by
// rewriteDeviceSyntax, against the stand-in runtime.
func buildHostRunner(t *testing.T, cxx string, r hostRunner) string {
	t.Helper()
	hostBuildMu.Lock()
	b := hostBuilds[r.dir]
	if b == nil {
		b = &buildResult{}
		hostBuilds[r.dir] = b
	}
	hostBuildMu.Unlock()
	b.once.Do(func() { b.path, b.out, b.err = compileHostRunner(cxx, r, runnerSourceFiles(t, r.dir)) })
	if b.err != nil {
		t.Fatalf("building runners/%s for the host: %v\n%s", r.dir, b.err, b.out)
	}
	return b.path
}

func compileHostRunner(cxx string, r hostRunner, files []string) (string, []byte, error) {
	work, err := os.MkdirTemp("", "host-harness-")
	if err != nil {
		return "", nil, err
	}
	overlay := filepath.Join(work, "src")
	shim := filepath.Join(work, "shim")
	write := func(p, body string) error {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(body), 0o600)
	}
	if !r.plain {
		if err := write(filepath.Join(shim, "cuda_runtime.h"), cudaShimSource); err != nil {
			return "", nil, err
		}
		if err := write(filepath.Join(shim, "hip", "hip_runtime.h"), hipShimSource); err != nil {
			return "", nil, err
		}
		if r.shimExtra != "" {
			if err := write(filepath.Join(shim, "shim_extra.h"), r.shimExtra); err != nil {
				return "", nil, err
			}
		}
	}
	for name, body := range r.extraFiles {
		if err := write(filepath.Join(shim, name), body); err != nil {
			return "", nil, err
		}
	}
	rewrote := 0
	for _, f := range files {
		rel := strings.TrimPrefix(filepath.ToSlash(f), r.dir+"/")
		rel = strings.TrimPrefix(rel, commonDir+"/")
		switch filepath.Ext(f) {
		case ".cu", ".cuh", ".h", ".cc", ".hpp", ".cpp":
		default:
			continue
		}
		body, err := os.ReadFile(f) //nolint:gosec // a path under runners/
		if err != nil {
			return "", nil, err
		}
		out, n := rewriteDeviceSyntax(string(body))
		rewrote += n
		if strings.Contains(out, "<<<") || regexp.MustCompile(`\basm\s+volatile\b`).MatchString(out) {
			return "", nil, fmt.Errorf("%s still holds device syntax after the rewrite; extend rewriteDeviceSyntax", f)
		}
		if err := write(filepath.Join(overlay, rel), out); err != nil {
			return "", nil, err
		}
	}
	bin := filepath.Join(work, r.dir)
	args := []string{"-std=c++17", "-O1", "-w", "-pthread", "-DBURNIN_BUILT_TARGETS=\"sm_90\"",
		"-I", overlay, "-I", filepath.Join(overlay, "kmsg"), "-I", shim}
	for _, d := range r.defines {
		args = append(args, "-D"+d)
	}
	args = append(args, "-x", "c++")
	for _, s := range r.sources {
		args = append(args, filepath.Join(overlay, s))
	}
	args = append(args, "-o", bin)
	if runtime.GOOS == "linux" {
		args = append(args, "-ldl", "-lpthread")
	}
	args = append(args, r.link...)
	if out, err := exec.Command(cxx, args...).CombinedOutput(); err != nil {
		return "", out, err
	}
	_ = rewrote
	return bin, nil, nil
}

// TestHostHarnessRowsAreHonest holds each registered runner to what the
// harness can prove about it: a real directory, a source that exists, at least
// one case, never a case that accepts Pass, and measurands its sources print.
func TestHostHarnessRowsAreHonest(t *testing.T) {
	if len(hostRunners) == 0 {
		t.Fatal("no runner is registered with the host harness")
	}
	for dir, r := range hostRunners {
		if _, ok := conformanceMatrix[dir]; !ok {
			t.Errorf("runners/%s is registered with the host harness but has no conformance row", dir)
		}
		if dirHasGoSources(t, dir) {
			t.Errorf("runners/%s is a Go runner; its cases belong in the conformance matrix's exec cases", dir)
		}
		if len(r.sources) == 0 {
			t.Errorf("runners/%s names no source to build", dir)
		}
		for _, s := range r.sources {
			if _, err := os.Stat(filepath.Join(dir, s)); err != nil {
				t.Errorf("runners/%s: %v", dir, err)
			}
		}
		if len(r.cases) == 0 {
			t.Errorf("runners/%s registers no case", dir)
		}
		if len(conformanceMatrix[dir].measurands) == 0 {
			t.Errorf("runners/%s names no measurand, so no Error case can be judged for one", dir)
		}
		for _, c := range r.cases {
			for _, w := range c.want {
				if w == runner.VerdictPass {
					t.Errorf("runners/%s %q accepts Pass", dir, c.name)
				}
			}
		}
	}
}

// sigtermAfter is the kubelet stopping the pod d into the run.
// copyMarkFile is where the stand-in runtime records the runner's copies
// (CUDASHIM_COPY_MARK): one byte per copy call, for the first few.
const copyMarkFile = "copy-mark"

// afterCopies runs act once the runner has issued n copies, the runner's own
// evidence of how far it has got, in place of a sleep from process start that a
// loaded host can outrun. The runners read their baselines (an AER counter, an
// open kernel log) before the copy that follows them, so a fault injected here
// lands after the baseline and inside the window. If the copies never come
// within `within`, act runs anyway: the run still ends, and the case's marker
// shows whether the window was reached.
func afterCopies(n int, within time.Duration, act func(*caseDirs)) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, _ *os.Process) {
		path := filepath.Join(c.dir, copyMarkFile)
		deadline := time.Now().Add(within)
		for time.Now().Before(deadline) {
			if st, err := os.Stat(path); err == nil && st.Size() >= int64(n) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		act(c)
	}
}

// fileText returns a function that reads a file's current text ("" when it
// cannot be read).
func fileText(path string) func() string {
	return func() string {
		b, _ := os.ReadFile(path)
		return string(b)
	}
}

// loadRunningBound is how long afterOutput waits for the runner's own line
// before it acts anyway. It is a bound on a hung or broken runner, never a
// delay a healthy case spends: the case still ends, and its marker and verdict
// say that the window was not reached.
const loadRunningBound = 60 * time.Second

// afterOutput runs act `settle` after a whole line of the runner's stdout or
// stderr matches pattern, a multi-line regexp ("^key=" anchors a line). It is
// the evidence that the runner has reached a point of its run, in place of a
// sleep from process start that a loaded host can outrun or overshoot: the
// runner, not the clock, says where it is. Past loadRunningBound with no such
// line, act runs anyway. Nothing runs once the runner has exited.
func afterOutput(pattern string, settle time.Duration, act func(*caseDirs, *os.Process)) func(*caseDirs, *os.Process) {
	re := regexp.MustCompile(`(?m)` + pattern + `.*\n`)
	return func(c *caseDirs, p *os.Process) {
		stdout, stderr := filepath.Join(c.dir, "stdout"), filepath.Join(c.dir, "stderr")
		deadline := time.Now().Add(loadRunningBound)
		for time.Now().Before(deadline) {
			select {
			case <-c.exited:
				return
			default:
			}
			seen := false
			for _, f := range []string{stdout, stderr} {
				if b, err := os.ReadFile(f); err == nil && re.Match(b) {
					seen = true
				}
			}
			if seen {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		select {
		case <-c.exited:
			return
		case <-time.After(settle):
		}
		act(c, p)
	}
}

// signalOnceRunning delivers sig `settle` after the runner prints a line
// matching pattern (see afterOutput).
func signalOnceRunning(pattern string, settle time.Duration, sig os.Signal) func(*caseDirs, *os.Process) {
	return afterOutput(pattern, settle, func(_ *caseDirs, p *os.Process) { _ = p.Signal(sig) })
}

func sigtermAfter(d time.Duration) func(*caseDirs, *os.Process) { return signalAfter(d, sigterm) }

// errorOrFail is what an interrupted or faulted run may settle as.
var errorOrFail = []runner.Verdict{runner.VerdictError, runner.VerdictFail}

// onlyError is an interrupted run that must not even claim a finding.
var onlyError = []runner.Verdict{runner.VerdictError}

// declareNotApplicable turns a gap into "not applicable", with the reason: a
// fault that cannot arise for this runner at all (it drives no external tool,
// it reads no such counter).
func declareNotApplicable(dir string, id caseID, reason string) {
	row := conformanceMatrix[dir]
	delete(row.gaps, id)
	if row.notApplicable == nil {
		row.notApplicable = map[caseID]string{}
	}
	row.notApplicable[id] = reason
	conformanceMatrix[dir] = row
}
