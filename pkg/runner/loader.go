package runner

import (
	"regexp"
	"strings"
)

// loaderRefusal matches the whole of the line glibc's dynamic loader prints
// when a program needs a symbol version the C library it found does not have:
//
//	/opt/tool/bin/tool: /lib/x86_64-linux-gnu/libc.so.6: version `GLIBC_2.42' not found (required by /opt/tool/bin/tool)
//
// The loader then exits 1 before a line of the program has run. It is
// anchored at both ends and spells out every fixed word, so a runner's own
// sentence that merely says "not found" does not match.
var loaderRefusal = regexp.MustCompile("^[^:\n]+: [^:\n]+: version `[^`'\n]+' not found \\(required by [^)\n]+\\)$")

// contractMarker matches any verdict marker a runner prints: an upper-case
// token ending in _PASS, _FAIL, _SKIP or _ERROR at the start of a line.
var contractMarker = regexp.MustCompile(`(?m)^[A-Z][A-Z0-9_]*_(PASS|FAIL|SKIP|ERROR)\b`)

// loaderRefusalMessage is the dynamic loader's line from an exit 1, or ""
// when that exit 1 is the runner's own Fail.
//
// Exit 1 is the runner contract's Fail, a verdict on the hardware, and it is
// also the exit of a program the dynamic loader would not start (a program
// built against a newer glibc than the image provides). That program never
// ran, so the hardware is unjudged. The loader's line is read only when the
// runner said nothing in the contract's terms — no key=value line and no
// marker on any of the given streams — because a runner that printed either
// ran, and its exit 1 stands.
//
// lines are the runner's own lines: a fenced artifact's payload is not one.
// extra is any further stream to read (stderr, where a dispatcher keeps it
// apart from stdout).
func (r Result) loaderRefusalMessage(lines []string, extra string) string {
	if r.ExitCode != 1 || r.Verdict != VerdictFail || !r.ReportedNothing() || r.DeclaredPass {
		return ""
	}
	all := append(append([]string{}, lines...), strings.Split(extra, "\n")...)
	if contractMarker.MatchString(strings.Join(all, "\n")) {
		return ""
	}
	for _, line := range all {
		if line = strings.TrimSpace(line); loaderRefusal.MatchString(line) {
			return line
		}
	}
	return ""
}

// refusedByLoader turns an exit 1 the dynamic loader produced into an Error
// carrying the loader's line as its Message; any other result is returned
// unchanged. See loaderRefusalMessage.
func (r Result) refusedByLoader(lines []string, extra string) Result {
	if line := r.loaderRefusalMessage(lines, extra); line != "" {
		r.Verdict = VerdictError
		r.Message = line
	}
	return r
}

// ParseStreams is Parse for a dispatcher that keeps the runner's stderr apart
// from its stdout (`burnin run`; a pod's log already merges the two). Metrics
// and markers are read from stdout exactly as Parse reads them; stderr is read
// only for the dynamic loader's refusal, so a program that never started is an
// Error on both dispatchers alike.
func ParseStreams(kind, stdout, stderr string, exitCode int) Result {
	res := Parse(kind, stdout, exitCode)
	_, lines := extractArtifacts(stdout)
	return res.refusedByLoader(lines, stderr)
}
