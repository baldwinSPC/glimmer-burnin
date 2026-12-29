//go:build unix

package localrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The line podman-docker's /usr/bin/docker writes to stderr on every call.
const shimBanner = "Emulate Docker CLI using podman. Create /etc/containers/nodocker to quiet msg."

// installFakes writes each named script into a fresh directory and makes that
// directory the whole of PATH.
func installFakes(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	return dir
}

// podman-docker's shim, as Debian and Fedora ship it: the banner, then podman.
const shimScript = `echo "` + shimBanner + `" >&2
exec podman "$@"
`

const podmanScript = `if [ "$1" = --version ]; then echo "podman version 5.4.2"; exit 0; fi
`

// #594: --runtime auto on a host whose docker is podman-docker's shim runs
// podman itself, with podman's device flags.
func TestAutoDetectRunsPodmanBehindThePodmanDockerShim(t *testing.T) {
	dir := installFakes(t, map[string]string{"docker": shimScript, "podman": podmanScript})
	rt, err := DetectRuntime()
	if err != nil {
		t.Fatalf("DetectRuntime: %v", err)
	}
	if want := filepath.Join(dir, "podman"); rt.Binary != want || rt.GPUFlagStyle != GPUFlagCDI {
		t.Errorf("detected %s (%s), want %s (%s)", rt.Binary, rt.GPUFlagStyle, want, GPUFlagCDI)
	}
}

// A shim whose podman is not on PATH is still podman, so it keeps the shim and
// takes podman's device flags.
func TestAutoDetectKeepsAShimWithNoPodmanOnPathAsPodman(t *testing.T) {
	dir := installFakes(t, map[string]string{"docker": `echo "` + shimBanner + `" >&2
echo "podman version 5.4.2"
`})
	rt, err := DetectRuntime()
	if err != nil {
		t.Fatalf("DetectRuntime: %v", err)
	}
	if want := filepath.Join(dir, "docker"); rt.Binary != want || rt.GPUFlagStyle != GPUFlagCDI {
		t.Errorf("detected %s (%s), want %s (%s)", rt.Binary, rt.GPUFlagStyle, want, GPUFlagCDI)
	}
}

// A real docker is still preferred over podman, with docker's own flags.
func TestAutoDetectKeepsARealDocker(t *testing.T) {
	dir := installFakes(t, map[string]string{
		"docker": `echo "Docker version 27.3.1, build ce12230"
`,
		"podman": podmanScript,
	})
	rt, err := DetectRuntime()
	if err != nil {
		t.Fatalf("DetectRuntime: %v", err)
	}
	if want := filepath.Join(dir, "docker"); rt.Binary != want || rt.GPUFlagStyle != GPUFlagDockerNative {
		t.Errorf("detected %s (%s), want %s (%s)", rt.Binary, rt.GPUFlagStyle, want, GPUFlagDockerNative)
	}
}

// runThroughShim runs one test through a CLIRuntime whose binary is a docker
// that prints the shim's banner and then behaves as body says.
func runThroughShim(t *testing.T, body string) (TestResult, Execution) {
	t.Helper()
	dir := installFakes(t, map[string]string{"docker": `echo "` + shimBanner + `" >&2
` + body})
	rt := &CLIRuntime{Binary: filepath.Join(dir, "docker")}
	exec, err := rt.Run(context.Background(), RunSpec{Image: "example.invalid/runner:test"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	rep, err := Run(context.Background(), onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0), rt, Hooks{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(rep.Results) != 1 {
		t.Fatalf("got %d results, want 1", len(rep.Results))
	}
	return rep.Results[0], exec
}

// The banner is not part of what the runtime said about the container.
func TestTheShimsBannerIsNotTheRuntimesOutput(t *testing.T) {
	res, exec := runThroughShim(t, `echo tflops=101
`)
	if res.Phase != api.RunPassed {
		t.Errorf("phase = %s (%q), want Passed", res.Phase, res.Message)
	}
	if strings.Contains(exec.Stderr, "Emulate Docker CLI") {
		t.Errorf("Stderr = %q, want the shim's banner removed", exec.Stderr)
	}
}

// A runtime that could not start the container says why after its progress
// lines, and that line is the message, never the banner.
func TestARuntimeFailureShowsTheRuntimesError(t *testing.T) {
	rows := []struct {
		name, stderr, want string
	}{
		{"podman", "Trying to pull example.invalid/runner:test...\nError: initializing source docker://example.invalid/runner:test: pinging container registry example.invalid: no such host",
			"Error: initializing source docker://example.invalid/runner:test"},
		{"docker", "Unable to find image 'example.invalid/runner:test' locally\ndocker: Error response from daemon: pull access denied for example.invalid/runner.\nSee 'docker run --help'.",
			"docker: Error response from daemon: pull access denied"},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			res, _ := runThroughShim(t, `printf '%s\n' "`+r.stderr+`" >&2
exit 125
`)
			if res.Phase != api.RunError {
				t.Fatalf("phase = %s, want Error", res.Phase)
			}
			if !strings.Contains(res.Message, r.want) || strings.Contains(res.Message, "Emulate Docker CLI") {
				t.Errorf("message = %q, want it to carry %q and not the shim's banner", res.Message, r.want)
			}
		})
	}
}

// A stop that fails through the shim reports the runtime's error, not the
// banner.
func TestAFailedStopThroughTheShimReportsTheRuntimesError(t *testing.T) {
	out := shimBanner + "\nError: no container with name or ID \"burnin-x\" found: no such container\n"
	if got, want := failure([]byte(out), errors.New("exit status 125")), `Error: no container with name or ID "burnin-x" found: no such container`; got != want {
		t.Errorf("failure = %q, want %q", got, want)
	}
}

// A deadline kill's message keeps the sentence saying the container was
// killed, even when the runner's stderr mentions an error further down.
func TestADeadlineKillKeepsTheDeadlineSentence(t *testing.T) {
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0),
		&fakeRuntime{steps: []Execution{{
			ExitCode: -1,
			TimedOut: true,
			Stderr: "container exceeded its 1s deadline and was killed — no verdict was reported. rank 0: starting soak\n" +
				"rank 0: recv error on peer 1, retrying\n",
		}}})
	if got.Phase != api.RunError || !strings.Contains(got.Message, "exceeded its 1s deadline and was killed") {
		t.Errorf("phase %s, message %q, want Error naming the deadline kill", got.Phase, got.Message)
	}
}

// A deadline kill still leads the message when the runner printed a progress
// line first. Seen on a two-node nccl soak whose peer rank was killed: rank 0's
// last stdout line was its 15 s SNAPSHOT, and the record read as that snapshot,
// with nothing saying the container had been killed at its deadline.
func TestADeadlineKillLeadsOverTheRunnersLastProgressLine(t *testing.T) {
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0),
		&fakeRuntime{steps: []Execution{{
			ExitCode: -1,
			TimedOut: true,
			Stdout:   "| SNAPSHOT seq=1 elapsed_s=15.15 batches=48 wrong=0 min_busbw_gbs=17.5\nmiscompares=0\n",
			Stderr:   "container exceeded its 4m0s deadline and was killed — no verdict was reported. rank=0/2\n",
		}}})
	if got.Phase != api.RunError || !strings.HasPrefix(got.Message, "container exceeded its 4m0s deadline and was killed") {
		t.Errorf("phase %s, message %q, want an Error led by the deadline kill", got.Phase, got.Message)
	}
	if !strings.Contains(got.Message, "SNAPSHOT seq=1") {
		t.Errorf("message %q dropped the runner's last words", got.Message)
	}
}

// A runner's own Error keeps the first line of its stderr: the error-line rule
// is for the runtime's own failures, and a runner's later line that merely
// mentions an error is not its account of what happened.
func TestARunnersOwnErrorKeepsItsFirstStderrLine(t *testing.T) {
	for _, code := range []int{3, 137} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0),
				&fakeRuntime{steps: []Execution{{
					ExitCode: code,
					Stderr:   "hipMalloc of 64 GiB failed: out of memory\necc errors: 0\n",
				}}})
			if got.Phase != api.RunError || !strings.Contains(got.Message, "hipMalloc of 64 GiB failed") {
				t.Errorf("phase %s, message %q, want Error carrying the first stderr line", got.Phase, got.Message)
			}
		})
	}
}

// #607: nerdctl and podman exit 1 for their own launch failures as well as for
// a runner's FAIL. A container that never started is Error, with the runtime's
// own line in its message, never Failed; a runner's own exit 1 stays Failed and
// keeps the tail of its stderr when it measured nothing. Either way the
// original exit and streams reach OnExecution.
func TestRuntimeExitOneSeparatesLaunchErrorsFromRunnerFailures(t *testing.T) {
	for _, row := range []struct {
		name, binary, stdout, stderr, detail string
		phase                                api.RunPhase
	}{
		{"nerdctl CNI launch", "nerdctl", "", "Trying to start container\nFATA[0000] failed to set up network", "FATA[0000] failed to set up network", api.RunError},
		{"nerdctl OCI launch", "nerdctl", "", `time="2026-12-08T12:00:00Z" level=fatal msg="failed to create task"`, "failed to create task", api.RunError},
		{"podman image launch", "podman", "", "Error: initializing source docker://example.invalid/runner:test", "initializing source", api.RunError},
		{"podman behind the docker shim", "docker", "", shimBanner + "\nError: netavark: unable to create network", "netavark: unable to create network", api.RunError},
		{"real failure without metrics", "nerdctl", "", "diagnostic header\nstep one\nstep two\nGPU self-test reported a fault", "step one\nstep two\nGPU self-test reported a fault", api.RunFailed},
		{"measured runner failure", "nerdctl", "tflops=4\n", "FATA[0000] runner detected a fault", "", api.RunFailed},
		{"docker's exit 1 is the runner's", "docker", "", "Error: oci runtime error: lookalike from a runner", "lookalike from a runner", api.RunFailed},
	} {
		t.Run(row.name, func(t *testing.T) {
			script := fmt.Sprintf("printf '%%s' '%s'\nprintf '%%s' '%s' >&2\nexit 1\n", row.stdout, row.stderr)
			dir := installFakes(t, map[string]string{row.binary: script})
			rt := &CLIRuntime{Binary: filepath.Join(dir, row.binary)}
			var raw Execution
			rep, err := Run(context.Background(), onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0), rt, Hooks{
				OnExecution: func(_ string, _ int32, e Execution) { raw = e },
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Results) != 1 {
				t.Fatalf("got %d results, want 1", len(rep.Results))
			}
			res := rep.Results[0]
			if res.Phase != row.phase || !strings.Contains(res.Message, row.detail) {
				t.Errorf("verdict = %s, message %q, want %s carrying %q", res.Phase, res.Message, row.phase, row.detail)
			}
			if row.phase == api.RunError && len(res.RunnerImages) != 0 {
				t.Errorf("RunnerImages = %v, want none: the runtime ran no image", res.RunnerImages)
			}
			if want := withoutShimBanner(row.stderr); raw.ExitCode != 1 || raw.Stdout != row.stdout || raw.Stderr != want {
				t.Errorf("OnExecution saw %+v, want exit 1 and the original streams", raw)
			}
			if got := res.Attempts[0].ExitCode; got != 1 {
				t.Errorf("attempt exit code = %d, want the process's own 1", got)
			}
		})
	}
}
