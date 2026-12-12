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
package main

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
)

var (
	versionRe = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
	// headingRe matches "## [x.y.z]" and "## [x.y.z] - date".
	headingRe = regexp.MustCompile(`^## \[([^\]]+)\]`)
	// linkDefRe matches the "[0.10.4]: https://..." reference definitions that
	// close the file; they belong to the file, not to the last section.
	linkDefRe = regexp.MustCompile(`^\[[^\]]+\]:\s`)
)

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
	fmt.Print(out)
}
