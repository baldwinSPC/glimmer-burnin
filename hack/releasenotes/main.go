// Command releasenotes is `go run ./hack/releasenotes -version v0.10.5`: it
// prints the body of that version's section of CHANGELOG.md (Keep a Changelog
// form, "## [0.10.5] - 2026-12-01"), for release.yml to use as the draft
// release notes.
//
// It fails, rather than printing something, when the section is missing or
// empty. A release whose notes are a guess is worse than one that stops and
// says the changelog was not written: CHANGELOG.md is the record of what a
// release changed, and hack/changelog already refuses a chart version with no
// section, so this is the same rule applied to the tag.
//
// With -acknowledged-stale-pins it prints instead the runners whose stale pins
// that section acknowledges, one per line, sorted, and nothing when it
// acknowledges none. The acknowledgement is a bullet under "### Known issues"
// that starts "Published with `acknowledge_stale_pins`", the wording every
// release since v0.10.1 used, followed by one nested bullet per runner whose
// first word is the runner's name in backticks. release.yml passes the
// acknowledgement to publish-operator.yml only when this list is exactly the
// list hack/checkpins reports, so a tag can ship stale pins only when its own
// notes name every one of them, and nothing else.
package main

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

var (
	versionRe = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
	// headingRe matches "## [x.y.z]" and "## [x.y.z] - date".
	headingRe = regexp.MustCompile(`^## \[([^\]]+)\]`)
	// linkDefRe matches the "[0.10.4]: https://..." reference definitions that
	// close the file; they belong to the file, not to the last section.
	linkDefRe = regexp.MustCompile(`^\[[^\]]+\]:\s`)
	// ackBullet opens a stale-pin acknowledgement under "### Known issues".
	ackBullet = "- Published with `acknowledge_stale_pins`"
	// ackRunnerRe is one acknowledged runner: a nested bullet naming it first.
	ackRunnerRe = regexp.MustCompile("^  - `([a-z0-9][a-z0-9-]*)`")
)

// acknowledgedStalePins returns the runners whose stale pins a section body
// (as section returns it) acknowledges, sorted, or none. An acknowledgement
// that names no runner, or names one twice, is an error rather than a blanket
// waiver: what it covers has to be readable in the notes.
func acknowledgedStalePins(body string) ([]string, error) {
	var names []string
	inKnown, inAck, found := false, false, false
	seen := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#") {
			inKnown = strings.TrimSpace(line) == "### Known issues"
			inAck = false
			continue
		}
		if inKnown && strings.HasPrefix(line, ackBullet) {
			if found {
				return nil, fmt.Errorf("the section acknowledges stale pins twice; name them in one bullet")
			}
			inAck, found = true, true
			continue
		}
		if !inAck {
			continue
		}
		if strings.HasPrefix(line, "- ") {
			inAck = false
			continue
		}
		if m := ackRunnerRe.FindStringSubmatch(line); m != nil {
			if seen[m[1]] {
				return nil, fmt.Errorf("the stale-pin acknowledgement names %s twice", m[1])
			}
			seen[m[1]] = true
			names = append(names, m[1])
		}
	}
	if found && len(names) == 0 {
		return nil, fmt.Errorf("the section acknowledges stale pins but names no runner; list each as a nested bullet starting with its name in backticks")
	}
	sort.Strings(names)
	return names, nil
}

// section returns the body of the changelog section for version (a tag such as
// v0.10.5), without its heading, trimmed.
func section(changelog, version string) (string, error) {
	if !versionRe.MatchString(version) {
		return "", fmt.Errorf("%q is not a release tag (vMAJOR.MINOR.PATCH[-prerelease])", version)
	}
	want := strings.TrimPrefix(version, "v")
	var body []string
	in := false
	for _, line := range strings.Split(changelog, "\n") {
		if m := headingRe.FindStringSubmatch(line); m != nil {
			if in {
				break
			}
			in = m[1] == want
			continue
		}
		if in {
			body = append(body, line)
		}
	}
	if !in {
		return "", fmt.Errorf("CHANGELOG.md has no section for [%s]; write it (go run ./hack/changeloggen drafts one) before tagging", want)
	}
	for len(body) > 0 && (strings.TrimSpace(body[len(body)-1]) == "" || linkDefRe.MatchString(strings.TrimSpace(body[len(body)-1]))) {
		body = body[:len(body)-1]
	}
	out := strings.TrimSpace(strings.Join(body, "\n"))
	if out == "" {
		return "", fmt.Errorf("the CHANGELOG.md section for [%s] is empty", want)
	}
	return out + "\n", nil
}

func main() {
	version := flag.String("version", "", "release tag, e.g. v0.10.5")
	path := flag.String("changelog", "CHANGELOG.md", "changelog to read")
	acked := flag.Bool("acknowledged-stale-pins", false, "print the runners whose stale pins the section acknowledges, one per line, instead of the notes")
	flag.Parse()
	data, err := os.ReadFile(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	out, err := section(string(data), *version)
	if err != nil {
		fmt.Fprintln(os.Stderr, "releasenotes:", err)
		os.Exit(1)
	}
	if *acked {
		names, err := acknowledgedStalePins(out)
		if err != nil {
			fmt.Fprintln(os.Stderr, "releasenotes:", err)
			os.Exit(1)
		}
		for _, n := range names {
			fmt.Println(n)
		}
		return
	}
	fmt.Print(out)
}
