package localrun

import (
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

const loaderLine = "/usr/local/tool/bin/tool: /lib/x86_64-linux-gnu/libc.so.6: version `GLIBC_2.42' not found " +
	"(required by /usr/local/tool/bin/tool)"

// #1284: a program the dynamic loader refuses exits 1 before it runs, with the
// loader's line on stderr. That is an Error, not a Fail, and the line is its
// message.
func TestALoaderRefusalIsAnErrorWithTheLoadersLine(t *testing.T) {
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0),
		&fakeRuntime{steps: []Execution{{ExitCode: 1, Stderr: loaderLine + "\n"}}})
	if got.Phase != api.RunError {
		t.Fatalf("phase = %s, want Error: %s", got.Phase, got.Message)
	}
	if got.Message != loaderLine {
		t.Errorf("message = %q\nwant the loader's line, once", got.Message)
	}
}

// The same words inside a runner's own FAIL message are its verdict.
func TestLoaderWordsInAFailMessageStayAFail(t *testing.T) {
	for name, e := range map[string]Execution{
		"on stdout": {ExitCode: 1, Stdout: "TOOL_FAIL: " + loaderLine + "\n"},
		"on stderr": {ExitCode: 1, Stderr: "TOOL_FAIL: " + loaderLine + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0),
				&fakeRuntime{steps: []Execution{e}})
			if got.Phase != api.RunFailed {
				t.Fatalf("phase = %s, want Failed: %s", got.Phase, got.Message)
			}
		})
	}
}

// A library missing altogether exits 127, which is outside the contract.
func TestAMissingLibraryIsAnError(t *testing.T) {
	missing := "/usr/local/tool/bin/tool: error while loading shared libraries: libfoo.so.1: " +
		"cannot open shared object file: No such file or directory"
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0),
		&fakeRuntime{steps: []Execution{{ExitCode: 127, Stderr: missing + "\n"}}})
	if got.Phase != api.RunError {
		t.Fatalf("phase = %s, want Error: %s", got.Phase, got.Message)
	}
	if !strings.Contains(got.Message, "libfoo.so.1") {
		t.Errorf("message = %q, want the loader's line kept", got.Message)
	}
}
