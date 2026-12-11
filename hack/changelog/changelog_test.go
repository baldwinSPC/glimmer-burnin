// Package changelog guards the release documents: CHANGELOG.md,
// docs/compatibility.md and docs/upgrading.md.
//
// A changelog nobody is made to update is a changelog that stops at the last
// release somebody remembered. The cheapest fact available in CI to compare it
// against is the version the chart pins, because a release is not cut until the
// pin PR has merged, and the pin PR cannot merge while this test fails. A tag
// would be the more direct fact, but CI's checkout is shallow and fetches no
// tags, so the tag check below runs where tags exist and says so where they do
// not, rather than passing silently.
package changelog

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

func read(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return string(data)
}

// chartVersion returns Chart.yaml's version, after checking appVersion is the
// same release with the "v" the image tag carries.
func chartVersion(t *testing.T) string {
	t.Helper()
	chart := read(t, "deploy/charts/glimmer-burnin/Chart.yaml")
	field := func(key string) string {
		for _, line := range strings.Split(chart, "\n") {
			if strings.HasPrefix(line, key) {
				return strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, key)), `"`)
			}
		}
		t.Fatalf("Chart.yaml has no %s", key)
		return ""
	}
	version, app := field("version:"), field("appVersion:")
	if app != "v"+version {
		t.Fatalf("Chart.yaml has version %s and appVersion %s; they must name one release", version, app)
	}
	return version
}

var releaseHeading = regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\] - \d{4}-\d{2}-\d{2}$`)

// semverLess orders two X.Y.Z strings numerically (0.10.0 is after 0.9.0).
func semverLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return false
}

// The version the chart pins has a section in CHANGELOG.md.
func TestTheChangelogCoversTheVersionTheChartPins(t *testing.T) {
	version := chartVersion(t)
	log := read(t, "CHANGELOG.md")

	if !strings.Contains(log, "\n## [Unreleased]\n") {
		t.Error("CHANGELOG.md has no \"## [Unreleased]\" section. Changes merged after a release " +
			"are recorded there until the next one is cut.")
	}
	if !strings.Contains(log, "\n## ["+version+"] - ") {
		t.Errorf("CHANGELOG.md has no section for %s, the version deploy/charts/glimmer-burnin/Chart.yaml "+
			"pins. Move Unreleased under a \"## [%s] - YYYY-MM-DD\" heading and add its compare link.",
			version, version)
	}
	if !strings.Contains(log, "\n["+version+"]: https://") {
		t.Errorf("CHANGELOG.md has no compare link for [%s] at the bottom", version)
	}
}

// The newest release tag has a section in CHANGELOG.md. Where the checkout has
// no tags (CI's shallow clone) this says so and does not pretend.
func TestTheNewestTagHasAChangelogSection(t *testing.T) {
	out, err := exec.Command("git", "-C", filepath.Join("..", ".."), "tag", "--list", "v[0-9]*.[0-9]*.[0-9]*").Output()
	if err != nil {
		t.Skipf("git is not usable here (%v); TestTheChangelogCoversTheVersionTheChartPins still ran", err)
	}
	var tags []string
	for _, tag := range strings.Fields(string(out)) {
		if m := regexp.MustCompile(`^v(\d+\.\d+\.\d+)$`).FindStringSubmatch(tag); m != nil {
			tags = append(tags, m[1])
		}
	}
	if len(tags) == 0 {
		t.Skip("this checkout has no release tags (a shallow CI clone); " +
			"TestTheChangelogCoversTheVersionTheChartPins is the check that runs there")
	}
	sort.Slice(tags, func(i, j int) bool { return semverLess(tags[i], tags[j]) })
	newest := tags[len(tags)-1]
	if !strings.Contains(read(t, "CHANGELOG.md"), "\n## ["+newest+"] - ") {
		t.Errorf("the newest release tag is v%s and CHANGELOG.md has no section for it", newest)
	}
}

// Release sections are in descending order, so the top of the file is the
// newest release, and each has a date: an undated heading is a draft.
func TestTheChangelogIsInOrder(t *testing.T) {
	log := read(t, "CHANGELOG.md")
	var versions []string
	for _, m := range releaseHeading.FindAllStringSubmatch(log, -1) {
		versions = append(versions, m[1])
	}
	if len(versions) < 10 {
		t.Fatalf("found %d dated release headings; this guard is not reading the changelog", len(versions))
	}
	for i := 1; i < len(versions); i++ {
		if !semverLess(versions[i], versions[i-1]) {
			t.Errorf("CHANGELOG.md lists %s above %s; newest first", versions[i-1], versions[i])
		}
	}
	// Every "## [" heading is Unreleased or matched the dated pattern above.
	if got, want := strings.Count(log, "\n## ["), len(versions)+1; got != want {
		t.Errorf("CHANGELOG.md has %d \"## [\" headings, %d of them dated releases plus Unreleased; "+
			"one is malformed (want \"## [X.Y.Z] - YYYY-MM-DD\")", got, len(versions))
	}
}

var imageRef = regexp.MustCompile("`(ghcr\\.io/baldwinspc/glimmer-burnin-[a-z0-9-]+:v[0-9][0-9.]*)`")

// The "Current defaults" table in docs/compatibility.md is exactly the table in
// pkg/runnerimages: every default image is listed at its pinned tag, and
// nothing is listed that is not a default.
func TestTheCompatibilityMatrixListsTheCurrentDefaults(t *testing.T) {
	doc := read(t, "docs/compatibility.md")
	version := chartVersion(t)

	i := strings.Index(doc, "### Current defaults (v"+version+")")
	if i < 0 {
		t.Fatalf("docs/compatibility.md has no \"### Current defaults (v%s)\" section; "+
			"update it together with the chart's version", version)
	}
	section := doc[i:]
	if j := strings.Index(section[4:], "\n#"); j >= 0 {
		section = section[:j+4]
	}

	listed := map[string]bool{}
	for _, m := range imageRef.FindAllStringSubmatch(section, -1) {
		listed[m[1]] = true
	}
	want := map[string]bool{}
	for _, ref := range runnerimages.All() {
		// The matrix names each image by tag; the default also pins its digest.
		ref, _, _ = strings.Cut(ref, "@")
		want[ref] = true
	}
	if len(want) < 10 {
		t.Fatalf("runnerimages.All() returned %d images; this guard is not reading what it thinks", len(want))
	}
	for ref := range want {
		if !listed[ref] {
			t.Errorf("docs/compatibility.md does not list the default image %s", ref)
		}
	}
	for ref := range listed {
		if !want[ref] {
			t.Errorf("docs/compatibility.md lists %s, which is not a default image in pkg/runnerimages", ref)
		}
	}
}

// shellCommands returns the commands in the sh fences of doc, with backslash
// continuations joined onto one line.
func shellCommands(doc string) []string {
	var cmds []string
	var cur []string
	in := false
	for _, line := range strings.Split(doc, "\n") {
		switch {
		case strings.HasPrefix(line, "```sh"):
			in = true
			continue
		case strings.HasPrefix(line, "```"):
			in = false
			continue
		}
		if !in {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, "\\") {
			cur = append(cur, strings.TrimSpace(strings.TrimSuffix(trimmed, "\\")))
			continue
		}
		cur = append(cur, trimmed)
		if s := strings.TrimSpace(strings.Join(cur, " ")); s != "" {
			cmds = append(cmds, s)
		}
		cur = nil
	}
	return cmds
}

func argAfter(words []string, flag string) string {
	for i := 0; i+1 < len(words); i++ {
		if words[i] == flag {
			return words[i+1]
		}
	}
	return ""
}

// The commands in docs/upgrading.md are runnable as written: a path given to
// kubectl apply exists in this checkout, a URL is never given to it, server-side
// apply is used for CRDs, and the tag named is the one the chart pins. This is
// the same standard the chart README's CRD section is held to.
func TestTheUpgradeGuideCommandsAreValid(t *testing.T) {
	version := chartVersion(t)
	cmds := shellCommands(read(t, "docs/upgrading.md"))

	var crdApplies, checkouts int
	for _, cmd := range cmds {
		words := strings.Fields(cmd)
		if strings.HasPrefix(cmd, "kubectl apply") {
			path := argAfter(words, "-f")
			switch {
			case path == "":
				t.Errorf("kubectl apply with no -f argument: %q", cmd)
			case strings.Contains(path, "://"):
				t.Errorf("kubectl apply -f takes a file or local directory, not the URL %q", path)
			default:
				info, err := os.Stat(filepath.Join("..", "..", path))
				if err != nil || !info.IsDir() {
					t.Errorf("%q: %s is not a directory in this checkout (%v)", cmd, path, err)
				}
			}
			if strings.HasSuffix(strings.TrimSuffix(argAfter(words, "-f"), "/"), "crd") ||
				strings.HasSuffix(strings.TrimSuffix(argAfter(words, "-f"), "/"), "crds") {
				crdApplies++
				if !strings.Contains(cmd, "--server-side") {
					t.Errorf("a CRD apply without --server-side: %q. Client-side apply writes the whole "+
						"object into an annotation, which the larger CRDs exceed.", cmd)
				}
			}
		}
		if strings.HasPrefix(cmd, "git checkout ") {
			checkouts++
			if got := words[len(words)-1]; got != "v"+version {
				t.Errorf("the guide checks out %s; the chart pins v%s", got, version)
			}
		}
		if strings.Contains(cmd, "helm show crds") {
			if v := argAfter(words, "--version"); v != version {
				t.Errorf("helm show crds asks for %q; the chart is %s", v, version)
			}
		}
	}
	if crdApplies < 2 || checkouts == 0 {
		t.Fatalf("found %d CRD apply and %d checkout command(s); expected both the chart and config/ "+
			"forms and a checkout, so this guard is not reading the guide", crdApplies, checkouts)
	}
}

// Every "###" heading is one of Keep a Changelog's, or this project's "Known
// issues", and every bullet is a bullet: the format hack/changeloggen drafts in.
// This is the whole of what CI asserts about the text. Whether a line is a good
// one is a maintainer's call.
func TestTheChangelogUsesKeepAChangelogSections(t *testing.T) {
	allowed := map[string]bool{"Added": true, "Changed": true, "Deprecated": true,
		"Removed": true, "Fixed": true, "Security": true, "Known issues": true}
	for n, line := range strings.Split(read(t, "CHANGELOG.md"), "\n") {
		if h, ok := strings.CutPrefix(line, "### "); ok && !allowed[h] {
			t.Errorf("CHANGELOG.md:%d: %q is not a Keep a Changelog section", n+1, line)
		}
		if strings.HasPrefix(line, "* ") {
			t.Errorf("CHANGELOG.md:%d: bullets are \"- \", not \"* \"", n+1)
		}
	}
}
