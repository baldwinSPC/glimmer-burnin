// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// THE IMAGE STAGE (#629): the C++ half of "no device" and "Error emits no
// measurand".
//
// A CUDA or ROCm runner's entry logic is C++ that only nvcc or hipcc can
// build, and both exist only inside its image's build stage, so no host test
// can run it. Its built image can be run, though: ci.yml's runner-images job
// loads the image it just built and runs it on the hosted runner, which has no
// GPU, no driver and no /dev/kfd. The runtime inside finds no device, and the
// binary has to say so by the contract — an Error (the CUDA runtime with no
// driver), or exit 2 with its own *_SKIP marker (HIP with no device) — with no
// measurand carrying a value.
//
// runners/common/conformance-stage runs the image and records the result;
// TestImageStageNoDevice judges it with the same judge() the Go runners'
// black-box cases use. It is a delegation in the matrix like any other, and
// TestImageStageCoversEveryGPURunner keeps the matrix, the script's own idea
// of which runners it applies to, and ci.yml's wiring in step.
//
// FAIL-CLOSED. The image is run in the same job that built it, after the
// build, with no continue-on-error: a build that cannot be loaded, a docker
// that cannot start it, a run that hangs, or a judge that never ran (the step
// checks for the file it writes) fails that runner's image check.

// imageStageRef is the delegation a CUDA or ROCm runner's "no device" names.
const imageStageRef = "imagestage_test.go:TestImageStageNoDevice"

// imageStageScript is the script, relative to runners/.
const imageStageScript = "common/conformance-stage"

// imageStageDirEnv names the directory conformance-stage wrote its record to.
// Unset, TestImageStageNoDevice has nothing to judge and skips; CI sets it in
// the runner-images job and checks the judge wrote imageStageJudged.
const imageStageDirEnv = "BURNIN_IMAGE_STAGE_DIR"

// imageStageJudged is the file TestImageStageNoDevice writes once it has
// judged a record and found it conforming.
const imageStageJudged = "judged"

// isEvidence reports whether a key is registered in pkg/contract as Evidence:
// context a threshold may not be set on — the run's own configuration echoed
// back (durationRequestedS, clockFloorPct), the arch the image was built for
// (builtCudaArch). A runner may print those before it looks for a device, and
// no gate can turn them into a verdict. Every other key — an Acceptance metric,
// or one pkg/contract has not classified — is a measurand on a no-device run.
func isEvidence(name string) bool {
	m, ok := contract.Lookup(name)
	return ok && m.ThresholdUse == contract.ThresholdUseEvidence
}

// reachedTheDevice matches a no-device REASON: the text a runner gives after
// its *_SKIP or *_ERROR marker. An Error from a missing variable or a bad flag
// is also an Error with no measurand, and proves nothing about the no-device
// path, so the reason itself must be about a device. Only the marker's reason
// is read — never key=value lines (built_cuda_arch would say "cuda" on every
// CUDA run, whatever stopped it) and never stderr. Upper-case identifiers with
// an underscore (BURNIN_*, GDS_PATH) are removed from the reason first: a
// variable's name says nothing about a device.
var (
	reachedTheDevice = regexp.MustCompile(`(?i)accelerator|device|driver|cuda|\bhip|rocm|gpu`)
	upperIdentifier  = regexp.MustCompile(`\b[A-Z][A-Z0-9]*_[A-Z0-9_]+\b`)
	verdictMarker    = regexp.MustCompile(`(?m)^[A-Z][A-Z0-9_]*_(SKIP|ERROR)\b:?[ \t]*(.*)$`)
)

// noDeviceReasons returns the reasons stdout gives after the marker that
// matches the exit code: *_SKIP for exit 2, *_ERROR otherwise.
func noDeviceReasons(stdout string, code int) []string {
	want := "ERROR"
	if code == 2 {
		want = "SKIP"
	}
	var reasons []string
	for _, m := range verdictMarker.FindAllStringSubmatch(stdout, -1) {
		if m[1] == want {
			reasons = append(reasons, m[2])
		}
	}
	return reasons
}

// reasonIsNoDevice reports whether any marker reason is about a device.
func reasonIsNoDevice(stdout string, code int) bool {
	for _, r := range noDeviceReasons(stdout, code) {
		if reachedTheDevice.MatchString(upperIdentifier.ReplaceAllString(r, "")) {
			return true
		}
	}
	return false
}

// gpuImageRunner is the Go-side answer to "does the image stage apply":
// a runner with no Go sources whose Dockerfile builds on the CUDA or ROCm
// toolchain image. conformance-stage's `applies` must agree.
func gpuImageRunner(t *testing.T, dir string) bool {
	t.Helper()
	if dirHasGoSources(t, dir) {
		return false
	}
	df, err := os.ReadFile(filepath.Join(dir, "Dockerfile")) //nolint:gosec // a path under runners/
	if err != nil {
		return false
	}
	return regexp.MustCompile(`(?m)^\s*FROM\s+\$\{(CUDA|ROCM)_IMAGE\}`).Match(df)
}

func TestImageStageNoDevice(t *testing.T) {
	dir := os.Getenv(imageStageDirEnv)
	if dir == "" {
		t.Skipf("%s is not set: this judges a record conformance-stage wrote after running a built image, "+
			"which only ci.yml's runner-images job does", imageStageDirEnv)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the directory CI names
		if err != nil {
			t.Fatalf("the stage record is incomplete, so the stage did not run: %v", err)
		}
		return string(b)
	}
	kind := strings.TrimSpace(read("runner"))
	code, err := strconv.Atoi(strings.TrimSpace(read("exit")))
	if err != nil {
		t.Fatalf("unreadable exit code in the stage record: %v", err)
	}
	stdout, stderr := read("stdout"), read("stderr")

	entry, ok := conformanceMatrix[kind]
	if !ok {
		t.Fatalf("runners/%s has no row in the conformance matrix", kind)
	}
	if !gpuImageRunner(t, kind) {
		t.Fatalf("runners/%s is not a CUDA or ROCm runner without Go sources; the image stage does not apply", kind)
	}
	if !contains(entry.delegated[caseNoDevice], imageStageRef) {
		t.Fatalf("runners/%s's matrix row does not delegate %q to %s", kind, caseNoDevice, imageStageRef)
	}

	problems := judgeImageStage(t, kind, stdout, stderr, code, entry)
	report := fmt.Sprintf("exit %d\n--- stdout ---\n%s--- stderr (head) ---\n%s", code, stdout, head(stderr, 1500))
	if len(problems) > 0 {
		t.Fatalf("runners/%s, run with no device, does not conform to the runner contract:\n  - %s\n%s",
			kind, strings.Join(problems, "\n  - "), report)
	}
	parseKind, _ := kindForDir(kind)
	t.Logf("runners/%s with no device: %s\n%s", kind, runner.Parse(string(parseKind), stdout, code).Verdict, report)
	if err := os.WriteFile(filepath.Join(dir, imageStageJudged), []byte(kind+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// judgeImageStage applies judge() to a no-device run. The verdict wanted is
// the one the exit code claims, provided it is Skip or Error: a host with no
// device can neither pass nor fail hardware. Every key the runner prints is a
// measurand here unless pkg/contract registers it as Evidence, and so is any
// key the run printed that its sources do not name (a key assembled at
// runtime). Keys are compared by the name pkg/runner stores them under, and
// the output is parsed as the TestKind the directory implements: the operator
// parses gemm-sweep-rocm's stdout as gemm-sweep, with gemm-sweep's aliases and
// skip markers, so judging it under the directory name would judge a parse
// that never happens.
func judgeImageStage(t *testing.T, dir, stdout, _ string, code int, entry conformance) []string {
	t.Helper()
	tk, _ := kindForDir(dir)
	kind := string(tk)
	var problems []string
	want := runner.VerdictError
	switch code {
	case 0, 1:
		problems = append(problems, fmt.Sprintf("exit %d with no device: nothing was measured, so the run can "+
			"neither pass nor fail — it is an Error, or a Skip with its marker", code))
	case 2:
		want = runner.VerdictSkip
	}
	if !reasonIsNoDevice(stdout, code) {
		problems = append(problems, "no *_SKIP or *_ERROR reason matching the exit code names a device, driver "+
			"or runtime, so the run stopped before the no-device decision (a configuration error, say) and "+
			"proves nothing about it")
	}

	printed, err := ekPrintedKeys(dir)
	if err != nil {
		t.Fatalf("reading runners/%s's printed keys: %v", dir, err)
	}
	res := runner.Parse(kind, stdout, code)
	seen := map[string]bool{}
	var measurands []string
	add := func(k string) {
		name := canonical(kind, k)
		if !seen[name] && !isEvidence(name) {
			seen[name] = true
			measurands = append(measurands, name)
		}
	}
	for _, k := range append(append([]string{}, entry.measurands...), printed...) {
		add(k)
	}
	for k := range res.Metrics {
		add(k)
	}
	for k := range res.Unmeasurable {
		add(k)
	}
	sort.Strings(measurands)
	stage := entry
	stage.measurands = measurands
	return append(problems, judge(kind, stdout, code, stage, execCase{id: caseNoDevice, want: want})...)
}

// requiredEnvRefusal matches a string literal in which a runner refuses to
// start because a variable is missing: "GDS_PATH is unset: ...",
// "BURNIN_VARIANT_PRECISION is not set. ...". That is the shape every such
// refusal in runners/ takes; a comment does not start with a quote.
var requiredEnvRefusal = regexp.MustCompile(`"([A-Z][A-Z0-9_]*) is (?:unset|not set)\b`)

// TestImageStageEnvCoversRequiredVariables keeps conformance-stage's
// stage_env table honest. A runner that refuses to start without a variable
// exits Error on that refusal before it looks for a device; run with no
// environment, the image stage would judge a configuration error and prove
// nothing about "no device". So every variable a stage runner's own sources
// refuse to run without must be in the table, and every entry in the table
// must name a stage runner and a variable its sources read.
func TestImageStageEnvCoversRequiredVariables(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available to run conformance-stage")
	}
	stageEnv := func(dir string) map[string]string {
		out, err := exec.Command("bash", imageStageScript, "env", dir).Output() //nolint:gosec // our own script
		if err != nil {
			t.Fatalf("conformance-stage env %s: %v", dir, err)
		}
		env := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line == "" {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok || k == "" || v == "" {
				t.Fatalf("conformance-stage env %s printed %q, want KEY=VALUE", dir, line)
			}
			env[k] = v
		}
		return env
	}
	sources := func(dir string) string {
		var b strings.Builder
		for _, pat := range []string{"*.cc", "*.cu", "*.cuh", "*.h", "*.hpp", "*.cpp", "*.hip"} {
			files, err := filepath.Glob(filepath.Join(dir, pat))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				if strings.HasSuffix(f, "_test.cc") || strings.HasSuffix(f, "_test.cu") {
					continue
				}
				body, err := os.ReadFile(f) //nolint:gosec // a path under runners/
				if err != nil {
					t.Fatal(err)
				}
				b.Write(body)
				b.WriteByte('\n')
			}
		}
		return b.String()
	}

	required := 0
	for _, dir := range runnerDirs(t) {
		env := stageEnv(dir)
		if !gpuImageRunner(t, dir) {
			if len(env) > 0 {
				t.Errorf("conformance-stage's stage_env has an entry for runners/%s, which the image stage does not run", dir)
			}
			continue
		}
		src := sources(dir)
		for _, m := range requiredEnvRefusal.FindAllStringSubmatch(src, -1) {
			required++
			if _, ok := env[m[1]]; !ok {
				t.Errorf("runners/%s refuses to start without %s, but conformance-stage's stage_env does not "+
					"supply it: the image stage would judge that refusal, not the no-device path. Add the "+
					"value the runner's sample uses", dir, m[1])
			}
		}
		for k := range env {
			if !strings.Contains(src, `"`+k+`"`) {
				t.Errorf("conformance-stage's stage_env gives runners/%s %s, which its sources never read", dir, k)
			}
		}
	}
	if required == 0 {
		t.Fatal("found no required-variable refusal in any image-stage runner; the pattern no longer matches " +
			"how runners refuse, so this test checks nothing")
	}
}

// TestImageStageJudgeRejectsAConfigError is the fail-open case the stage
// once had: gemm-sweep exited Error on a missing variable, and passed because
// its built_cuda_arch key (and stderr) said "cuda". The judge must read only
// the marker's reason.
func TestImageStageJudgeRejectsAConfigError(t *testing.T) {
	entry := conformanceMatrix["gemm-sweep"]
	for _, tc := range []struct {
		name, stdout, stderr string
		code                 int
		ok                   bool
	}{
		{"missing variable, cuda only in a key", "built_cuda_arch=sm_120a\n" +
			"GEMM_SWEEP_ERROR: BURNIN_VARIANT_PRECISION is not set. gemm-sweep runs ONE precision per execution\n",
			"libcuda.so.1: cannot open shared object file\n", 3, false},
		{"another config error after keys", "built_cuda_arch=sm_120a\ngemm_precision=bf16\n" +
			"GEMM_SWEEP_ERROR: BURNIN_WINDOW_SECONDS must be positive\n", "", 3, false},
		{"a skip reason on an Error exit", "GEMM_SWEEP_SKIP: no accelerator visible to this container\n" +
			"GEMM_SWEEP_ERROR: bad flag\n", "", 3, false},
		{"no marker at all", "built_cuda_arch=sm_120a\nno usable CUDA device\n", "", 3, false},
		{"no driver", "built_cuda_arch=sm_120a\ngemm_precision=bf16\nwindow_seconds=60\n" +
			"GEMM_SWEEP_ERROR: no usable CUDA device (cudaGetDeviceCount): CUDA driver version is insufficient " +
			"for CUDA runtime version\n", "", 3, true},
		{"no device, skipped", "gemm_precision=bf16\nGEMM_SWEEP_SKIP: no accelerator visible to this container\n",
			"", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems := judgeImageStage(t, "gemm-sweep", tc.stdout, tc.stderr, tc.code, entry)
			if tc.ok && len(problems) > 0 {
				t.Errorf("judge rejected a conforming no-device run: %v", problems)
			}
			if !tc.ok && len(problems) == 0 {
				t.Error("judge accepted a run that never reached the no-device decision")
			}
		})
	}
}

// TestImageStageCoversEveryGPURunner holds the three ends together: the
// runners the script applies to, the matrix rows that delegate "no device"
// to the stage, and the Go-side derivation, must be one set.
func TestImageStageCoversEveryGPURunner(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available to run conformance-stage")
	}
	info, err := os.Stat(imageStageScript)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("runners/%s is not executable; ci.yml runs it directly", imageStageScript)
	}
	n := 0
	for _, dir := range runnerDirs(t) {
		goSide := gpuImageRunner(t, dir)
		err := exec.Command("bash", imageStageScript, "applies", dir).Run() //nolint:gosec // our own script
		var exitErr *exec.ExitError
		var script bool
		switch {
		case err == nil:
			script = true
		case errors.As(err, &exitErr) && exitErr.ExitCode() == 1:
		default:
			t.Fatalf("conformance-stage applies %s: %v", dir, err)
		}
		if script != goSide {
			t.Errorf("runners/%s: conformance-stage says applies=%v, the Go derivation says %v", dir, script, goSide)
		}
		delegated := contains(conformanceMatrix[dir].delegated[caseNoDevice], imageStageRef)
		if delegated != goSide {
			t.Errorf("runners/%s: the image stage applies=%v, but its matrix row delegates %q to it=%v",
				dir, goSide, caseNoDevice, delegated)
		}
		if goSide {
			n++
		}
	}
	if n == 0 {
		t.Fatal("the image stage applies to no runner; if no CUDA or ROCm C++ runner is left, remove it")
	}
}

// TestImageStageIsWiredIntoCI checks ci.yml's runner-images job runs the stage
// and the judge, checks the judge ran, and cannot swallow a failure.
func TestImageStageIsWiredIntoCI(t *testing.T) {
	body, err := os.ReadFile(ciWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	wf := string(body)
	start := strings.Index(wf, "\n  runner-images:\n")
	if start < 0 {
		t.Fatal("ci.yml has no runner-images job")
	}
	job := wf[start+1:]
	if end := regexp.MustCompile(`\n  [a-z][a-z0-9-]*:\n`).FindStringIndex(job[1:]); end != nil {
		job = job[:end[0]+1]
	}
	for _, want := range []string{
		"runners/" + imageStageScript + " applies",
		"runners/" + imageStageScript + " run",
		imageStageDirEnv,
		"-run '^TestImageStageNoDevice$'",
		imageStageJudged,
		"load: ${{ steps.stage.outputs.applies == 'true' }}",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("ci.yml's runner-images job does not contain %q", want)
		}
	}
	if strings.Contains(job, "continue-on-error") {
		t.Error("ci.yml's runner-images job has continue-on-error; a stage that fails must fail the check")
	}
}
