package localrun

import (
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// #1147: a runner killed by a signal said nothing about the kill. The stored
// Error was the runner's first stderr line, its header, so the result read as a
// runner that stopped by itself. The cause now leads, and that line follows as
// the runner's last output.
func TestASignalKilledRunnerSaysItWasKilled(t *testing.T) {
	const header = "[disk-io: /var/tmp/burnin-scratch/.burnin-disk-io.tmp, 65536 MiB in 1024 KiB blocks, 3535.1 GiB free]"
	cases := []struct {
		name   string
		exec   Execution
		lead   string
		absent []string
	}{
		{
			name: "SIGKILL, header-only stderr, OOM state not readable",
			exec: Execution{ExitCode: 137, Stderr: header + "\n"},
			lead: "killed by signal 9 (SIGKILL, exit 137); OOM state unknown",
		},
		{
			name:   "SIGKILL from outside, runtime says not OOM",
			exec:   Execution{ExitCode: 137, Stderr: header + "\n", OOM: runner.OOMNotKilled},
			lead:   "killed by signal 9 (SIGKILL, exit 137) — ",
			absent: []string{"OOM"},
		},
		{
			name: "SIGKILL by the OOM killer",
			exec: Execution{ExitCode: 137, Stderr: header + "\n", OOM: runner.OOMKilled},
			lead: "killed by signal 9 (SIGKILL, exit 137); out of memory (OOMKilled)",
		},
		{
			name:   "SIGTERM",
			exec:   Execution{ExitCode: 143, Stderr: header + "\n"},
			lead:   "killed by signal 15 (SIGTERM, exit 143) — ",
			absent: []string{"OOM"},
		},
		{
			name: "a code that is neither the contract's nor a signal's",
			exec: Execution{ExitCode: 42, Stderr: header + "\n"},
			lead: "exited 42, which is not a runner-contract code",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := runOne(t, onePlan(PlannedTest{Name: "disk-io", Spec: testSpec(), Required: true}, 0),
				&fakeRuntime{steps: []Execution{c.exec}})
			if got.Phase != api.RunError {
				t.Fatalf("phase = %s, want Error: %s", got.Phase, got.Message)
			}
			if !strings.HasPrefix(got.Message, c.lead) {
				t.Errorf("message = %q\nwant it to lead with %q", got.Message, c.lead)
			}
			if !strings.Contains(got.Message, "[last output: "+header+"]") {
				t.Errorf("message = %q\nwant the header kept as the runner's last output", got.Message)
			}
			for _, a := range c.absent {
				if strings.Contains(got.Message, a) {
					t.Errorf("message = %q\nmentions %q", got.Message, a)
				}
			}
		})
	}
}

// A runner that chose exit 3 delivered its own Error, and its message is left
// exactly as it was: nothing killed it.
func TestAContractErrorIsNotDescribedAsAKill(t *testing.T) {
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0),
		&fakeRuntime{steps: []Execution{{ExitCode: 3, Stderr: "could not open the device\n"}}})
	if got.Phase != api.RunError {
		t.Fatalf("phase = %s, want Error", got.Phase)
	}
	for _, s := range []string{"killed", "signal", "last output", "not a runner-contract code"} {
		if strings.Contains(got.Message, s) {
			t.Errorf("a runner-chosen exit 3 was described with %q: %q", s, got.Message)
		}
	}
	if !strings.Contains(got.Message, "could not open the device") {
		t.Errorf("the runner's own account is missing: %q", got.Message)
	}
}
