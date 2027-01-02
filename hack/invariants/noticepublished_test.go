package invariants

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// EVERY PUBLISHED RUNNER'S OWN NOTICE ENTRY NAMES ITS BASE (#1272).
//
// TestNoticeNamesEveryImageBase checks the "Image base layers" section: each
// Dockerfile's base has an entry there. That does not reach the runner entries
// a reader of one image looks at. Before this check, disk-io's entry said "no
// third-party component" with no word about its base, and ib-write-bw, nccl,
// gpudirect-rdma and the five published -rocm images had no entry of their
// own at all, though each ships a full distribution.
//
// So for every runner with a published default pin (pkg/runnerimages), this
// test finds the NOTICE entry headed by runners/<name> and requires a line
// "- <base> base" in it, where <base> is the final stage of that runner's
// Dockerfile: "distroless cc-debian13" for gcr.io/distroless/cc-debian13, the
// image reference itself (e.g. "ubuntu:24.04") for any other base.

// noticeRunnerHeading is an entry heading: two spaces, then one or more
// runners/<name> joined by ", ", a trailing comma when the list wraps onto the
// next line, or a " — " remark. Prose that starts with a runner path ("
// runners/ib-write-bw is pinned ...") is not a heading.
var (
	noticeRunnerHeading = regexp.MustCompile(`^  (runners/[a-z0-9-]+(?:, runners/[a-z0-9-]+)*)(,|\s+—.*)?$`)
	noticeRunnerCont    = regexp.MustCompile(`^  (runners/[a-z0-9-]+(?:, runners/[a-z0-9-]+)*),?$`)
	runnerPathToken     = regexp.MustCompile(`runners/([a-z0-9-]+)`)
)

// noticeRunnerEntries maps each runner named in an entry heading to the body
// lines of that entry: the lines indented four or more spaces up to the next
// line indented two spaces or less.
func noticeRunnerEntries(notice string) map[string][]string {
	lines := strings.Split(notice, "\n")
	entries := map[string][]string{}
	for i := 0; i < len(lines); i++ {
		m := noticeRunnerHeading.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		names := runnerPathToken.FindAllStringSubmatch(m[1], -1)
		wraps := m[2] == ","
		j := i + 1
		for wraps && j < len(lines) {
			c := noticeRunnerCont.FindStringSubmatch(lines[j])
			if c == nil {
				break
			}
			names = append(names, runnerPathToken.FindAllStringSubmatch(c[1], -1)...)
			wraps = strings.HasSuffix(lines[j], ",")
			j++
		}
		var body []string
		for ; j < len(lines); j++ {
			l := lines[j]
			if l != "" && !strings.HasPrefix(l, "    ") {
				break
			}
			body = append(body, l)
		}
		for _, n := range names {
			entries[n[1]] = append(entries[n[1]], body...)
		}
		i = j - 1
	}
	return entries
}

// baseLabel is how a runner entry names a base: distroless images by their
// short name with a "distroless" prefix, the way the entries already read,
// and every other base by its reference.
func baseLabel(base string) string {
	if short, ok := strings.CutPrefix(base, "gcr.io/distroless/"); ok {
		return "distroless " + short
	}
	return base
}

func TestNoticeNamesEachPublishedRunnerBase(t *testing.T) {
	root := filepath.Join("..", "..")
	entries := noticeRunnerEntries(read(t, "NOTICE"))

	published := runnerimages.PublishedRunners()
	if len(published) < 10 {
		t.Fatalf("pkg/runnerimages lists only %d published runners; the table or PublishedRunners changed shape", len(published))
	}
	names := make([]string, 0, len(published))
	for name := range published {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		rel := filepath.ToSlash(filepath.Join("runners", name, "Dockerfile"))
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Errorf("%s is published (%s) and has no %s: %v", name, published[name], rel, err)
			continue
		}
		label := baseLabel(finalBase(t, rel, string(data)))
		body, ok := entries[name]
		if !ok {
			t.Errorf("runners/%s is published (%s) and NOTICE has no entry headed runners/%s: add one with a %q line naming its base and the packages that base ships", name, published[name], name, "- "+label+" base")
			continue
		}
		want := regexp.MustCompile(`^\s+- ` + regexp.QuoteMeta(label) + ` base(\s|$)`)
		found := false
		for _, l := range body {
			if want.MatchString(l) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("runners/%s is published (%s) on %s, and its NOTICE entry has no %q line naming that base and its packages", name, published[name], label, "- "+label+" base")
		}
	}
}

// The entry parser: a wrapped heading list, a remark after the names, prose
// that only starts with a runner path, and an entry's end.
func TestNoticeRunnerEntriesParsing(t *testing.T) {
	notice := strings.Join([]string{
		"Third-party components",
		"",
		"  runners/a, runners/b,",
		"  runners/c",
		"    - distroless cc-debian13 base     glibc",
		"",
		"  runners/d — UNVERIFIED",
		"    - ubuntu:24.04 base               packages",
		"",
		"  runners/e is pinned deliberately, and this is prose.",
		"    - debian:trixie-slim base",
		"",
		"Next section",
		"    - indented, but not under a runner heading",
	}, "\n")
	got := noticeRunnerEntries(notice)
	for _, name := range []string{"a", "b", "c"} {
		if !strings.Contains(strings.Join(got[name], "\n"), "- distroless cc-debian13 base") {
			t.Errorf("runner %s: body %q does not carry the wrapped heading's base line", name, got[name])
		}
	}
	if !strings.Contains(strings.Join(got["d"], "\n"), "- ubuntu:24.04 base") {
		t.Errorf("runner d: body %q, want the ubuntu:24.04 line", got["d"])
	}
	if _, ok := got["e"]; ok {
		t.Errorf("prose starting with runners/e was parsed as an entry heading")
	}
	if strings.Contains(strings.Join(got["d"], "\n"), "trixie") {
		t.Errorf("runner d's entry ran past its end: %q", got["d"])
	}
	for in, want := range map[string]string{
		"gcr.io/distroless/cc-debian13":     "distroless cc-debian13",
		"gcr.io/distroless/static-debian12": "distroless static-debian12",
		"ubuntu:24.04":                      "ubuntu:24.04",
		"debian:trixie-slim":                "debian:trixie-slim",
	} {
		if got := baseLabel(in); got != want {
			t.Errorf("baseLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
