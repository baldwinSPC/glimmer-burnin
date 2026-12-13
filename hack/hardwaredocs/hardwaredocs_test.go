// Package hardwaredocs holds the day-one hardware runbook (docs/hardware) and
// the task guides (docs/guides) to the tree they describe.
//
// Those pages are read on the day a rack or a rented node arrives, or a node
// fails, by someone who will paste the commands as written. A subcommand that was renamed, a flag
// that was dropped, a kind that never merged or an annotation the operator no
// longer reads costs that day. So every `burnin` subcommand and flag, every
// test kind, every burnin.glimmer.ai/ key, every BURNIN_* variable, every
// sample file, every quoted image tag and every relative link in the pages is
// checked against the source here. The guides are also held to the metric
// registry, the API's field names, the repository's paths and test names, and
// every YAML document in any page must decode strictly.
//
// Three of the checks hold every page under docs/ and the README, not only the
// runbook and the guides: every `burnin` subcommand and flag exists, every
// relative link resolves, and no page calls a pull request open that has
// merged.
//
// Something that exists only in an open pull request may be named, but only
// from the pending tables below, and only on a page that cites that pull
// request. When it merges, delete its entry: the check then holds it to main.
package hardwaredocs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// runbook is every page of the runbook, under docs/. Adding a platform means
// adding its page, a row in day-one.md's platform table, and an entry here.
var runbook = []string{
	"hardware/day-one.md",
	"hardware/rtx-pro-6000.md",
	"hardware/b300.md",
	"hardware/mi355x.md",
	"hardware/gb300.md",
	"hardware/helios.md",
}

// guides are the task guides, under docs/. Each is linked from README.md's
// documentation table.
var guides = []string{
	"guides/qualify-a-rack.md",
	"guides/investigate-a-failed-node.md",
	"guides/write-a-runner.md",
}

// pages is every page this package checks.
var pages = append(append([]string{}, runbook...), guides...)

// pendingCommands are burnin subcommands the pages name that are not on main
// yet, each with the open pull request that adds it.
var pendingCommands = map[string]int{}

// pendingKinds are test kinds the pages name that are not on main yet.
var pendingKinds = map[string]int{}

// nestedCommands have a second word that is itself a subcommand.
var nestedCommands = map[string]bool{
	"attest": true, "baseline": true, "library": true, "history": true,
	"rma": true, "plan": true, "profile": true,
}

// localYAML are file names the pages use for files the reader writes, not
// samples in config/samples.
var localYAML = map[string]bool{
	"nccl-group.yaml":      true,
	"capture.yaml":         true,
	"tray-acceptance.yaml": true,
	"rack-acceptance.yaml": true,
	"site-link-probe.yaml": true,
}

const root = "../.."

func read(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return string(data)
}

type page struct {
	name string // under docs/, e.g. "hardware/b300.md"
	text string
}

func load(t *testing.T, names []string) []page {
	t.Helper()
	var out []page
	for _, p := range names {
		out = append(out, page{p, read(t, filepath.Join("docs", p))})
	}
	return out
}

func loadPages(t *testing.T) []page { return load(t, pages) }

// everyPage is every markdown page under docs/, plus the README (named
// "../README.md", so its links resolve from the repository root).
func everyPage(t *testing.T) []page {
	t.Helper()
	var names []string
	docs := filepath.Join(root, "docs")
	err := filepath.WalkDir(docs, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && strings.HasSuffix(path, ".md") {
			rel, err := filepath.Rel(docs, path)
			if err != nil {
				return err
			}
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) < 50 {
		t.Fatalf("found only %d pages under docs/; the walk is broken", len(names))
	}
	return load(t, append(names, "../README.md"))
}

// everyOtherPage is every markdown page outside docs/ other than the README:
// the top-level files, runner READMEs, chart and hack notes. Each is named
// relative to docs/ ("../runners/nccl/README.md"), so its links resolve from
// its own directory. Hidden directories and testdata fixtures are skipped.
func everyOtherPage(t *testing.T) []page {
	t.Helper()
	var names []string
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if e.IsDir() {
			name := e.Name()
			if rel != "." && (strings.HasPrefix(name, ".") || name == "testdata" || rel == "docs") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(rel, ".md") && rel != "README.md" {
			names = append(names, "../"+rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) < 30 {
		t.Fatalf("found only %d pages outside docs/; the walk is broken", len(names))
	}
	return load(t, names)
}

// helpFlags are the flags Go's flag package answers without defining them.
var helpFlags = map[string]bool{"h": true, "help": true}

// sources concatenates every non-test file under dirs whose name passes keep.
func sources(t *testing.T, keep func(string) bool, dirs ...string) string {
	t.Helper()
	fsys := os.DirFS(root)
	var b strings.Builder
	for _, d := range dirs {
		err := fs.WalkDir(fsys, d, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() {
				if e.Name() == "testdata" {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, "_test.go") || !keep(e.Name()) {
				return nil
			}
			data, err := fs.ReadFile(fsys, path)
			if err != nil {
				return err
			}
			b.Write(data)
			b.WriteByte('\n')
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

func goFiles(name string) bool { return strings.HasSuffix(name, ".go") }

// codeSegments returns every fenced code block's lines (with backslash
// continuations joined) and every inline code span outside fences.
func codeSegments(doc string) (fenced []string, inline []string) {
	in := false
	var prose strings.Builder
	var cont string
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			in = !in
			continue
		}
		if !in {
			prose.WriteString(line)
			prose.WriteByte('\n')
			continue
		}
		if strings.HasSuffix(line, `\`) {
			cont += strings.TrimSuffix(line, `\`) + " "
			continue
		}
		fenced = append(fenced, cont+line)
		cont = ""
	}
	span := regexp.MustCompile("`([^`\n]+)`")
	for _, m := range span.FindAllStringSubmatch(prose.String(), -1) {
		inline = append(inline, m[1])
	}
	return fenced, inline
}

func citesPR(doc string, pr int) bool {
	return regexp.MustCompile(`#` + strconv.Itoa(pr) + `\b`).MatchString(doc)
}

// invocation matches burnin as a command: at the start of a code line or span,
// after a shell prompt, or after "(", never as an argument ("helm install
// burnin oci://...").
var invocation = regexp.MustCompile(`(?:^\s*|\$\s*|\(\s*)burnin\s+([a-z][a-z-]*)((?:\s+[^\s;|&` + "`" + `]+)*)`)

// Every `burnin` subcommand in any page exists in the CLI's dispatch (or in a
// cited open pull request), and every flag given to it is one the CLI defines.
func TestBurninCommandsAndFlagsExist(t *testing.T) {
	mainSrc := read(t, "cmd/burnin/main.go")
	subs := map[string]bool{}
	caseLine := regexp.MustCompile(`(?m)^\s*case\s+(.+):\s*$`)
	quoted := regexp.MustCompile(`"([a-z][a-z-]*)"`)
	for _, m := range caseLine.FindAllStringSubmatch(mainSrc, -1) {
		for _, q := range quoted.FindAllStringSubmatch(m[1], -1) {
			subs[q[1]] = true
		}
	}
	if !subs["run"] || !subs["calibrate"] {
		t.Fatalf("could not read the subcommands from cmd/burnin/main.go: %v", subs)
	}
	for sub, pr := range pendingCommands {
		if subs[sub] {
			t.Errorf("`burnin %s` is on main now: delete its pendingCommands entry (#%d)", sub, pr)
		}
	}
	cli := sources(t, goFiles, "cmd/burnin")

	seen := 0
	for _, p := range everyPage(t) {
		fenced, inline := codeSegments(p.text)
		for _, seg := range append(fenced, inline...) {
			for _, m := range invocation.FindAllStringSubmatch(seg, -1) {
				seen++
				sub, rest := m[1], strings.Fields(m[2])
				if pr, ok := pendingCommands[sub]; ok {
					if !citesPR(p.text, pr) {
						t.Errorf("%s: `burnin %s` is only in open PR #%d, which the page does not cite", p.name, sub, pr)
					}
					continue
				}
				if !subs[sub] {
					t.Errorf("%s: `burnin %s` is not a subcommand in cmd/burnin/main.go", p.name, sub)
					continue
				}
				if nestedCommands[sub] && len(rest) > 0 && regexp.MustCompile(`^[a-z][a-z-]*$`).MatchString(rest[0]) {
					if !strings.Contains(cli, `"`+rest[0]+`"`) {
						t.Errorf("%s: `burnin %s %s`: no such subcommand in cmd/burnin", p.name, sub, rest[0])
					}
				}
				for _, tok := range rest {
					if !strings.HasPrefix(tok, "-") || tok == "-" {
						continue
					}
					name := strings.TrimLeft(tok, "-")
					name, _, _ = strings.Cut(name, "=")
					if !regexp.MustCompile(`^[a-z][a-z0-9-]*$`).MatchString(name) || helpFlags[name] {
						continue
					}
					if !strings.Contains(cli, `"`+name+`"`) {
						t.Errorf("%s: `burnin %s ... %s`: cmd/burnin defines no flag %q", p.name, sub, tok, name)
					}
				}
			}
		}
	}
	if seen < 20 {
		t.Fatalf("found only %d burnin invocations in the docs; the extraction is broken", seen)
	}
}

// Operator flags named in the pages are flags the manager defines.
func TestOperatorFlagsExist(t *testing.T) {
	manager := read(t, "cmd/main.go")
	flag := regexp.MustCompile(`--(rack-[a-z-]+|max-concurrent-nodes-per-rack|envelope-signing-key)`)
	for _, p := range loadPages(t) {
		for _, m := range flag.FindAllStringSubmatch(p.text, -1) {
			if !strings.Contains(manager, `"`+m[1]+`"`) {
				t.Errorf("%s: operator flag --%s is not defined in cmd/main.go", p.name, m[1])
			}
		}
	}
}

func isKind(k string) bool {
	if contract.TestKind(k) == contract.KindCustom {
		return true
	}
	for _, b := range contract.BuiltInKinds {
		if string(b) == k {
			return true
		}
	}
	return false
}

var kindToken = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// Every test kind the pages name, in YAML or in a table's Kind column, is a
// built-in kind (or one a cited open pull request adds), and every CRD kind in
// their YAML is a type in api/v1alpha1.
func TestKindsExist(t *testing.T) {
	api := sources(t, goFiles, "api/v1alpha1")
	yamlKind := regexp.MustCompile(`^\s*kind:\s*(\S+)\s*$`)
	span := regexp.MustCompile("`([^`]+)`")

	check := func(p page, k, where string) {
		if pr, ok := pendingKinds[k]; ok {
			if !citesPR(p.text, pr) {
				t.Errorf("%s: kind %q (%s) is only in open PR #%d, which the page does not cite", p.name, k, where, pr)
			}
			return
		}
		if !isKind(k) {
			t.Errorf("%s: %q (%s) is not a test kind in pkg/contract", p.name, k, where)
		}
	}

	for k, pr := range pendingKinds {
		if isKind(k) {
			t.Errorf("kind %q is on main now: delete its pendingKinds entry (#%d)", k, pr)
		}
	}

	checked := 0
	for _, p := range loadPages(t) {
		fenced, _ := codeSegments(p.text)
		for _, line := range fenced {
			m := yamlKind.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			checked++
			if k := m[1]; k[0] >= 'A' && k[0] <= 'Z' {
				if !strings.Contains(api, "type "+k+" struct") {
					t.Errorf("%s: kind: %s is not a type in api/v1alpha1", p.name, k)
				}
				continue
			}
			check(p, m[1], "YAML")
		}

		// Tables: the column whose header starts with "Kind".
		col := -1
		for _, line := range strings.Split(p.text, "\n") {
			if !strings.HasPrefix(line, "|") {
				col = -1
				continue
			}
			cells := strings.Split(strings.Trim(line, "|"), "|")
			if col < 0 {
				for i, c := range cells {
					if strings.HasPrefix(strings.TrimSpace(c), "Kind") {
						col = i
					}
				}
				continue
			}
			if col >= len(cells) || strings.HasPrefix(strings.TrimSpace(cells[0]), "---") {
				continue
			}
			for _, s := range span.FindAllStringSubmatch(cells[col], -1) {
				if kindToken.MatchString(s[1]) {
					checked++
					check(p, s[1], "Kind column")
				}
			}
		}
	}
	if checked < 40 {
		t.Fatalf("checked only %d kinds; the extraction is broken", checked)
	}
}

// Every burnin.glimmer.ai/ key and every BURNIN_* variable the pages name is
// one the code reads or writes.
func TestKeysAndVariablesExist(t *testing.T) {
	goSrc := sources(t, goFiles, "api", "internal", "pkg", "cmd", "runners")
	all := sources(t, func(n string) bool {
		for _, ext := range []string{".go", ".cc", ".cu", ".h", ".sh", ".py"} {
			if strings.HasSuffix(n, ext) {
				return true
			}
		}
		return n == "Dockerfile"
	}, "api", "internal", "pkg", "cmd", "runners")

	key := regexp.MustCompile(`burnin\.glimmer\.ai/[a-z0-9][a-z0-9.-]*[a-z0-9]`)
	env := regexp.MustCompile(`\bBURNIN_[A-Z0-9_]*[A-Z0-9]\b`)
	for _, p := range loadPages(t) {
		for _, k := range key.FindAllString(p.text, -1) {
			// Keys are built by pkg/identity from their name under the
			// configured domain; the pages show the default domain.
			built := `identity.Key("` + strings.TrimPrefix(k, "burnin.glimmer.ai/") + `")`
			if !strings.Contains(goSrc, k) && !strings.Contains(goSrc, built) {
				t.Errorf("%s: %s appears nowhere in the Go source", p.name, k)
			}
		}
		for _, v := range env.FindAllString(p.text, -1) {
			if !strings.Contains(all, v) {
				t.Errorf("%s: %s appears nowhere in the source", p.name, v)
			}
		}
	}
}

// Every sample the pages name exists.
func TestSamplesExist(t *testing.T) {
	path := regexp.MustCompile(`config/samples/([a-z0-9-]+\.yaml)`)
	bare := regexp.MustCompile(`^([a-z0-9-]+\.yaml)$`)
	for _, p := range loadPages(t) {
		names := map[string]bool{}
		for _, m := range path.FindAllStringSubmatch(p.text, -1) {
			if !strings.HasPrefix(m[1], "measured-") { // written by the reader, after calibration
				names[m[1]] = true
			}
		}
		_, inline := codeSegments(p.text)
		for _, s := range inline {
			if m := bare.FindStringSubmatch(s); m != nil && !localYAML[m[1]] {
				names[m[1]] = true
			}
		}
		for n := range names {
			if _, err := os.Stat(filepath.Join(root, "config", "samples", n)); err != nil {
				t.Errorf("%s: names config/samples/%s, which does not exist", p.name, n)
			}
		}
	}
}

// An image tag the pages quote for a kind with a default is the pin.
func TestQuotedTagsAreThePins(t *testing.T) {
	tag := regexp.MustCompile(`glimmer-burnin-([a-z0-9-]+):(v[0-9]+\.[0-9]+\.[0-9]+)`)
	for _, p := range loadPages(t) {
		for _, m := range tag.FindAllStringSubmatch(p.text, -1) {
			ref, ok := runnerimages.Default(contract.TestKind(m[1]))
			if !ok {
				t.Errorf("%s: quotes %s:%s, but %s has no pinned default", p.name, m[1], m[2], m[1])
				continue
			}
			ref, _, _ = strings.Cut(ref, "@")
			if !strings.HasSuffix(ref, ":"+m[2]) {
				t.Errorf("%s: quotes %s:%s, but the pin is %s", p.name, m[1], m[2], ref)
			}
		}
	}
}

// slug is the anchor GitHub gives a heading.
func slug(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return b.String()
}

// anchors are a page's heading anchors. GitHub gives a heading whose slug an
// earlier heading already took the suffix -1, -2, ... in document order.
func anchors(doc string) map[string]bool {
	out := map[string]bool{}
	used := map[string]int{}
	in := false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			in = !in
			continue
		}
		if !in && strings.HasPrefix(line, "#") {
			a := slug(strings.TrimLeft(line, "#"))
			if k := used[a]; k > 0 {
				used[a]++
				a = fmt.Sprintf("%s-%d", a, k)
			} else {
				used[a]++
			}
			out[a] = true
		}
	}
	return out
}

// Every relative link in any markdown page in the repository resolves, and
// every anchor into a markdown file names a heading in it.
func TestLinksResolve(t *testing.T) {
	link := regexp.MustCompile(`\]\(([^)\s]+)\)`)
	// Text in an inline code span is not markdown, so a regular expression
	// such as `^[a-z]([-a-z]*)$` quoted in one is not a link.
	codeSpan := regexp.MustCompile("`[^`\n]+`")
	for _, p := range append(everyPage(t), everyOtherPage(t)...) {
		dir := filepath.Join(root, "docs", filepath.Dir(p.name))
		for _, m := range link.FindAllStringSubmatch(codeSpan.ReplaceAllString(p.text, "``"), -1) {
			target := m[1]
			if strings.Contains(target, "://") {
				continue
			}
			file, frag, _ := strings.Cut(target, "#")
			full := filepath.Join(dir, filepath.Base(p.name))
			if file != "" {
				full = filepath.Join(dir, file)
			}
			data, err := os.ReadFile(full)
			if err != nil {
				if _, serr := os.Stat(full); serr != nil {
					t.Errorf("%s: link %q does not resolve", p.name, target)
				}
				continue
			}
			if frag != "" && strings.HasSuffix(full, ".md") && !anchors(string(data))[frag] {
				t.Errorf("%s: link %q names no heading in %s", p.name, target, filepath.Base(full))
			}
		}
	}
}

// day-one.md links every platform page, and the runbook is reachable from the
// README's documentation table and from the first-contact index.
func TestTheRunbookIsReachable(t *testing.T) {
	dayOne := read(t, "docs/hardware/day-one.md")
	for _, p := range runbook[1:] {
		if !strings.Contains(dayOne, "]("+filepath.Base(p)+")") {
			t.Errorf("day-one.md does not link %s", p)
		}
	}
	if !strings.Contains(read(t, "README.md"), "](docs/hardware/day-one.md)") {
		t.Error("README.md's documentation table does not link docs/hardware/day-one.md")
	}
	if !strings.Contains(read(t, "docs/first-contact/README.md"), "](../hardware/day-one.md)") {
		t.Error("docs/first-contact/README.md does not link ../hardware/day-one.md")
	}
}

// The checklist lists each ticket once, and its stated counts match its rows.
func TestTheChecklistAddsUp(t *testing.T) {
	doc := read(t, "docs/hardware/day-one.md")
	start := strings.Index(doc, "## needs-hardware checklist")
	if start < 0 {
		t.Fatal("day-one.md has no needs-hardware checklist")
	}
	row := regexp.MustCompile(`(?m)^\| #(\d+) \|[^|]*\|[^|]*\| ([^|]*)\|`)
	seen := map[string]bool{}
	var none, captureOnly []string
	for _, m := range row.FindAllStringSubmatch(doc[start:], -1) {
		if seen[m[1]] {
			t.Errorf("#%s is listed twice", m[1])
		}
		seen[m[1]] = true
		switch {
		case strings.Contains(m[2], "**no step**"):
			none = append(none, m[1])
		case strings.Contains(m[2], "**capture only**"):
			captureOnly = append(captureOnly, m[1])
		}
	}
	sort.Strings(none)
	labelled := len(seen) - 1 // #664 is listed but not labelled
	for _, claim := range []struct {
		n    int
		text string
	}{
		{labelled, "(" + strconv.Itoa(labelled) + ")"},
		{len(none), number(len(none)) + " have **no step**"},
		{len(captureOnly), number(len(captureOnly)) + " more"},
		{labelled - len(none) - len(captureOnly), strconv.Itoa(labelled-len(none)-len(captureOnly)) + " have a validating step"},
	} {
		if !strings.Contains(doc[start:], claim.text) {
			t.Errorf("the checklist's summary should say %q (rows: %d labelled, no step %v, capture only %v)",
				claim.text, labelled, none, captureOnly)
		}
	}
}

func number(n int) string {
	words := map[int]string{1: "One", 2: "Two", 3: "Three", 4: "Four", 5: "Five", 6: "Six",
		7: "Seven", 8: "Eight", 9: "Nine", 10: "Ten", 11: "Eleven", 12: "Twelve",
		13: "Thirteen", 14: "Fourteen", 15: "Fifteen"}
	if w, ok := words[n]; ok {
		return w
	}
	return strconv.Itoa(n)
}
