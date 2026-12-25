package runner

import "testing"

// loaderLine is what glibc's dynamic loader prints, before exiting 1, for a
// program built against a newer C library than the one it finds.
const loaderLine = "/usr/local/tool/bin/tool: /lib/x86_64-linux-gnu/libc.so.6: version `GLIBC_2.42' not found " +
	"(required by /usr/local/tool/bin/tool)"

// #1284: a program the loader refuses never ran, so its exit 1 is not a Fail.
func TestALoaderRefusalIsAnErrorNotAFail(t *testing.T) {
	for _, out := range []string{
		loaderLine + "\n",
		"starting tool\n" + loaderLine + "\n",
	} {
		got := Parse("custom", out, 1)
		if got.Verdict != VerdictError {
			t.Errorf("Parse(%q, 1).Verdict = %s, want Error", out, got.Verdict)
		}
		if got.Message != loaderLine {
			t.Errorf("Message = %q, want the loader's line", got.Message)
		}
	}
}

// A runner that printed anything in the contract's terms ran, and its exit 1
// stands, whatever words follow.
func TestARealFailStaysAFailBesideLoaderWords(t *testing.T) {
	for name, out := range map[string]string{
		"the words inside a FAIL message": "TOOL_FAIL: " + loaderLine + "\n",
		"a FAIL marker on its own line":   "TOOL_FAIL: link down\n" + loaderLine + "\n",
		"an ERROR marker":                 "TOOL_ERROR: child failed\n" + loaderLine + "\n",
		"a metric":                        "tflops=12\n" + loaderLine + "\n",
		"an n/a declaration":              "eccErrors=n/a\n" + loaderLine + "\n",
		"prose saying not found":          "tool: GLIBC_2.42 not found\n",
		"the line not on its own":         "error: " + loaderLine + " while probing\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := Parse("custom", out, 1); got.Verdict != VerdictFail {
				t.Errorf("Verdict = %s (%q), want Fail", got.Verdict, got.Message)
			}
		})
	}
}

// Only exit 1 is read for the loader's line: every other code keeps its own
// meaning, and 127 (a library missing altogether) is already an Error.
func TestALoaderLineChangesNoOtherExit(t *testing.T) {
	for code, want := range map[int]Verdict{0: VerdictPass, 3: VerdictError, 127: VerdictError} {
		if got := Parse("custom", loaderLine+"\n", code); got.Verdict != want {
			t.Errorf("exit %d: Verdict = %s, want %s", code, got.Verdict, want)
		}
	}
	missing := "/usr/local/tool/bin/tool: error while loading shared libraries: libfoo.so.1: " +
		"cannot open shared object file: No such file or directory\n"
	if got := Parse("custom", missing, 127); got.Verdict != VerdictError {
		t.Errorf("exit 127 with a missing library: Verdict = %s, want Error", got.Verdict)
	}
}

// `burnin run` keeps stderr apart, and the loader writes there.
func TestParseStreamsReadsTheLoaderLineFromStderr(t *testing.T) {
	got := ParseStreams("custom", "", loaderLine+"\n", 1)
	if got.Verdict != VerdictError || got.Message != loaderLine {
		t.Errorf("ParseStreams = %s %q, want Error with the loader's line", got.Verdict, got.Message)
	}
	for name, c := range map[string][2]string{
		"a FAIL marker on stdout":           {"TOOL_FAIL: link down\n", loaderLine + "\n"},
		"a metric on stdout":                {"tflops=12\n", loaderLine + "\n"},
		"the words inside a FAIL on stderr": {"", "TOOL_FAIL: " + loaderLine + "\n"},
		"a FAIL marker on stderr beside it": {"", "TOOL_FAIL: link down\n" + loaderLine + "\n"},
		"no loader line on either stream":   {"", "link down\n"},
	} {
		if got := ParseStreams("custom", c[0], c[1], 1); got.Verdict != VerdictFail {
			t.Errorf("%s: Verdict = %s, want Fail", name, got.Verdict)
		}
	}
}
