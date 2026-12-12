package hardwaredocs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// block is one fenced code block: its info string and its body.
type block struct {
	lang string
	body string
}

func fencedBlocks(doc string) []block {
	var out []block
	var cur *block
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if cur == nil {
				cur = &block{lang: strings.TrimPrefix(trimmed, "```")}
				continue
			}
			out = append(out, *cur)
			cur = nil
			continue
		}
		if cur != nil {
			cur.body += line + "\n"
		}
	}
	return out
}

// Every YAML document in a page that names a burnin.glimmer.ai object decodes
// strictly against the API types: a misspelled field the apiserver would drop
// is a gate that silently does nothing.
func TestEveryYAMLDocumentDecodesStrictly(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := burninv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme, scheme,
		json.SerializerOptions{Yaml: true, Strict: true})

	decoded := 0
	for _, p := range loadPages(t) {
		for _, b := range fencedBlocks(p.text) {
			if b.lang != "yaml" {
				continue
			}
			for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(b.body, -1) {
				if !strings.Contains(doc, "apiVersion: burnin.glimmer.ai/") {
					continue
				}
				decoded++
				if _, _, err := decoder.Decode([]byte(doc), nil, nil); err != nil {
					t.Errorf("%s: a YAML document does not decode strictly: %v", p.name, err)
				}
			}
		}
	}
	if decoded < 8 {
		t.Fatalf("decoded only %d documents; the extraction is broken", decoded)
	}
}

// customMetrics are metrics the guides gate on a site's own `custom` runner.
// pkg/contract deliberately does not know them.
var customMetrics = map[string]bool{"linkWidth": true}

// k8sFields are Kubernetes object fields the guides read with jq, which no
// source in this repository declares.
var k8sFields = map[string]bool{"data": true, "binaryData": true, "metadata": true, "items": true}

// vocabulary is every name the source declares: quoted strings and JSON tags
// in Go, C++ and shell, Go declarations, shell functions, and the keys of the
// chart's values and the workflows.
func vocabulary(t *testing.T) map[string]bool {
	code := sources(t, func(n string) bool {
		for _, ext := range []string{".go", ".h", ".cc", ".cu", ".cuh", ".sh"} {
			if strings.HasSuffix(n, ext) {
				return true
			}
		}
		return false
	}, "api", "internal", "pkg", "cmd", "runners", "hack")
	yaml := read(t, "deploy/charts/glimmer-burnin/values.yaml") +
		sources(t, func(n string) bool { return strings.HasSuffix(n, ".yml") }, ".github/workflows")

	out := map[string]bool{}
	add := func(re, text string) {
		for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(text, -1) {
			out[m[1]] = true
		}
	}
	add(`\\?"([A-Za-z_][A-Za-z0-9_]*)\\?[",]`, code)
	add(`\b(?:var|func|type|const)\s+([A-Za-z_][A-Za-z0-9_]*)`, code)
	add(`(?m)^\s*([a-z0-9_]+)\(\)`, code)
	add(`(?m)^\s*([A-Za-z_][A-Za-z0-9_]*):`, yaml)
	return out
}

func known(vocab map[string]bool, name string) bool {
	if _, ok := contract.Lookup(name); ok {
		return true
	}
	return vocab[name]
}

var (
	camel = regexp.MustCompile(`^[a-z][a-z0-9]*[A-Z][A-Za-z0-9]*$`)
	snake = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)+$`)
	quote = regexp.MustCompile(`'([^']*)'`)
	str   = regexp.MustCompile(`"[^"]*"`)
	field = regexp.MustCompile(`\.([A-Za-z_][A-Za-z0-9_]*)`)
	short = regexp.MustCompile(`\{\s*([A-Za-z][A-Za-z0-9]*(?:\s*,\s*[A-Za-z][A-Za-z0-9]*)*)\s*\}`)
)

// Every metric, status field, envelope field and runner key the guides name is
// one the tree declares: in a threshold, in inline code, in a --metric flag,
// and in every field a jq filter or a jsonpath reads.
func TestGuideMetricsAndFieldsExist(t *testing.T) {
	vocab := vocabulary(t)
	metricLine := regexp.MustCompile(`^\s*-?\s*metric:\s*(\S+)\s*$`)
	metricFlag := regexp.MustCompile(`--metric\s+[a-z0-9-]+/([A-Za-z0-9]+)`)

	checked := 0
	for _, p := range load(t, guides) {
		check := func(name, where string) {
			checked++
			if customMetrics[name] || k8sFields[name] {
				return
			}
			if !known(vocab, name) {
				t.Errorf("%s: %s %q is not a registered metric or a name the source declares", p.name, where, name)
			}
		}
		fenced, inline := codeSegments(p.text)
		for _, line := range fenced {
			if m := metricLine.FindStringSubmatch(line); m != nil {
				check(m[1], "threshold metric")
			}
		}
		for _, s := range inline {
			if camel.MatchString(s) || snake.MatchString(s) {
				check(s, "name")
			}
		}
		for _, m := range metricFlag.FindAllStringSubmatch(p.text, -1) {
			check(m[1], "--metric")
		}
		for _, b := range fencedBlocks(p.text) {
			if !strings.Contains(b.body, "jq ") && !strings.Contains(b.body, "jsonpath=") {
				continue
			}
			for _, q := range quote.FindAllStringSubmatch(b.body, -1) {
				expr := str.ReplaceAllString(q[1], `""`)
				for _, f := range field.FindAllStringSubmatch(expr, -1) {
					check(f[1], "field")
				}
				for _, s := range short.FindAllStringSubmatch(expr, -1) {
					for _, f := range strings.Split(s[1], ",") {
						check(strings.TrimSpace(f), "field")
					}
				}
			}
		}
	}
	if checked < 60 {
		t.Fatalf("checked only %d names; the extraction is broken", checked)
	}
}

// Every repository path a guide names in inline code exists. (The runbook
// names testdata directories its first fixtures will create, so it is not held
// to this.)
func TestRepositoryPathsExist(t *testing.T) {
	path := regexp.MustCompile(`^(api|cmd|config|deploy|docs|hack|internal|pkg|runners|\.github)/[A-Za-z0-9_./-]*$`)
	for _, p := range load(t, guides) {
		_, inline := codeSegments(p.text)
		for _, s := range inline {
			if !path.MatchString(s) || strings.Contains(s, "measured-") {
				continue
			}
			if _, err := os.Stat(filepath.Join(root, s)); err != nil {
				t.Errorf("%s: names %s, which does not exist", p.name, s)
			}
		}
	}
}

// Every Go test a page names as a guard exists, or is an Event reason.
func TestNamedGuardsExist(t *testing.T) {
	var b strings.Builder
	fsys := os.DirFS(root)
	err := fs.WalkDir(fsys, ".", func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && (e.Name() == ".git" || e.Name() == "testdata" || e.Name() == "bin") {
			return fs.SkipDir
		}
		if !e.IsDir() && strings.HasSuffix(path, "_test.go") {
			data, err := fs.ReadFile(fsys, path)
			if err != nil {
				return err
			}
			b.Write(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tests := b.String()
	events := sources(t, goFiles, "internal/controller")
	name := regexp.MustCompile("`(Test[A-Z][A-Za-z0-9_]*)`")
	seen := 0
	for _, p := range loadPages(t) {
		for _, m := range name.FindAllStringSubmatch(p.text, -1) {
			seen++
			// An Event reason (TestFailed) shares the shape; it is a quoted string.
			if !strings.Contains(tests, "func "+m[1]+"(") && !strings.Contains(events, `"`+m[1]+`"`) {
				t.Errorf("%s: names %s, which is not a test in the tree", p.name, m[1])
			}
		}
	}
	if seen < 10 {
		t.Fatalf("found only %d test names; the extraction is broken", seen)
	}
}

// Every operator series a page names is one the operator exports.
func TestOperatorSeriesExist(t *testing.T) {
	metrics := sources(t, goFiles, "internal/metrics")
	series := regexp.MustCompile(`burnin_operator_[a-z_]*[a-z]`)
	for _, p := range loadPages(t) {
		for _, s := range series.FindAllString(p.text, -1) {
			if !strings.Contains(metrics, `"`+s+`"`) {
				t.Errorf("%s: %s is not a series internal/metrics exports", p.name, s)
			}
		}
	}
}

// Each guide is linked from README.md's documentation table.
func TestTheGuidesAreReachable(t *testing.T) {
	readme := read(t, "README.md")
	for _, g := range guides {
		if !strings.Contains(readme, "](docs/"+g+")") {
			t.Errorf("README.md's documentation table does not link docs/%s", g)
		}
	}
}

// openPRs is every pull request the pages cite as open, and what it adds. It is
// checked in, not fetched, so the test runs without network: when one of these
// merges, delete its entry, and the test then names every page still calling
// it open.
var openPRs = map[int]string{
	884: "a fault watch that spans the whole run",
}

// prCitation matches "PR #1", "open PRs #1 and #2", "pull request #1, #2".
var prCitation = regexp.MustCompile(`(?i)\b(?:PRs?|pull requests?)\s+(#\d+(?:(?:\s*,\s*|\s+and\s+|,\s+and\s+)#\d+)*)`)

// Every pull request a page cites is in openPRs, and every entry in openPRs is
// still cited somewhere.
func TestCitedPullRequestsAreOpen(t *testing.T) {
	num := regexp.MustCompile(`#(\d+)`)
	cited := map[int]bool{}
	for _, p := range loadPages(t) {
		for _, m := range prCitation.FindAllStringSubmatch(p.text, -1) {
			for _, n := range num.FindAllStringSubmatch(m[1], -1) {
				pr, _ := strconv.Atoi(n[1])
				cited[pr] = true
				if _, ok := openPRs[pr]; !ok {
					t.Errorf("%s: cites pull request #%d, which is not in openPRs; if it merged, say what is on main instead", p.name, pr)
				}
			}
		}
	}
	for pr := range openPRs {
		if !cited[pr] {
			t.Errorf("openPRs lists #%d, which no page cites; delete the entry", pr)
		}
	}
}
