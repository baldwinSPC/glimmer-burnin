package firstcontact

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// First-contact plans are written before the hardware arrives (#776, and the
// checklists #772, #773 and #775 ask for). A plan nobody can find on the day
// is the same as no plan, and a plan missing its open questions or its
// go/no-go list is the half that decides whether thresholds get pinned. So
// each page must exist, be reachable from the documentation index, and carry
// the five sections docs/first-contact/README.md promises.

// platforms is every plan the index promises. Adding a platform means adding
// its page, a row in the index, and an entry here.
var platforms = []string{
	"gb300-nvl72",
	"helios",
	"hgx-b300",
	"hgx-h100",
	"mi300x-class",
}

// sections are the headings every plan carries, in this order.
var sections = []string{
	"## Platform facts",
	"## Capture, in order",
	"## Run thresholdless first",
	"## Open questions",
	"## Go/no-go",
}

const (
	indexRel = "docs/first-contact/README.md"
	topRel   = "README.md"
)

func read(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return string(data)
}

// linkTargets returns the targets of every inline markdown link and every
// reference-style link definition in doc.
func linkTargets(doc string) []string {
	var out []string
	inline := regexp.MustCompile(`\]\(([^)\s]+)\)`)
	for _, m := range inline.FindAllStringSubmatch(doc, -1) {
		out = append(out, m[1])
	}
	ref := regexp.MustCompile(`(?m)^\[[^\]]+\]:\s*(\S+)`)
	for _, m := range ref.FindAllStringSubmatch(doc, -1) {
		out = append(out, m[1])
	}
	return out
}

func linksTo(doc, target string) bool {
	for _, l := range linkTargets(doc) {
		if i := strings.IndexByte(l, '#'); i >= 0 {
			l = l[:i]
		}
		if l == target {
			return true
		}
	}
	return false
}

// The top-level documentation index links the first-contact index, so the
// plans are one click from where every other doc is listed.
func TestTheDocsIndexLinksTheFirstContactIndex(t *testing.T) {
	if !linksTo(read(t, topRel), indexRel) {
		t.Fatalf("%s does not link %s: the plans exist but nobody looking at the "+
			"documentation table will find them", topRel, indexRel)
	}
}

// Every plan exists and the first-contact index links it.
func TestEveryPlanExistsAndIsLinked(t *testing.T) {
	index := read(t, indexRel)
	for _, p := range platforms {
		file := p + ".md"
		if _, err := os.Stat(filepath.Join("..", "..", "docs", "first-contact", file)); err != nil {
			t.Errorf("docs/first-contact/%s: %v", file, err)
			continue
		}
		if !linksTo(index, file) {
			t.Errorf("%s does not link %s", indexRel, file)
		}
	}
}

// Every page in docs/first-contact is a plan this test knows about, so a new
// page cannot skip the section check by not being listed.
func TestNoUnlistedPlan(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("..", "..", "docs", "first-contact"))
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{"README.md": true}
	for _, p := range platforms {
		known[p+".md"] = true
	}
	for _, e := range entries {
		if !known[e.Name()] {
			t.Errorf("docs/first-contact/%s is not in this test's platforms list, "+
				"so nothing checks it has the sections a plan needs", e.Name())
		}
	}
}

// Every plan has the five sections, in order, and its open-questions and
// go/no-go sections are not empty.
func TestEveryPlanHasItsSections(t *testing.T) {
	for _, p := range platforms {
		rel := "docs/first-contact/" + p + ".md"
		doc := read(t, rel)
		last := -1
		for _, s := range sections {
			i := strings.Index(doc, "\n"+s+"\n")
			if i < 0 {
				t.Errorf("%s: missing section %q", rel, s)
				continue
			}
			if i < last {
				t.Errorf("%s: section %q is out of order", rel, s)
			}
			last = i
		}
		if !strings.Contains(section(doc, "## Open questions"), "\n- ") {
			t.Errorf("%s: the open-questions section lists nothing; a plan written "+
				"before the hardware arrives always has some", rel)
		}
		if !strings.Contains(section(doc, "## Go/no-go"), "- [ ]") {
			t.Errorf("%s: the go/no-go section has no checklist", rel)
		}
	}
}

// section returns the body of the level-two section headed h, up to the next
// level-two heading.
func section(doc, h string) string {
	i := strings.Index(doc, "\n"+h+"\n")
	if i < 0 {
		return ""
	}
	body := doc[i+len(h)+2:]
	if j := strings.Index(body, "\n## "); j >= 0 {
		body = body[:j]
	}
	return body
}
