// Package docclaims checks the statements in the documentation that a machine
// can check against the code, so that they cannot drift without CI saying so.
//
// It checks only facts with a mechanical source of truth: which kinds exist and
// which have a published default image, the tags the docs quote, and the GPU
// architecture lists in the runner Dockerfiles. It deliberately does not try to
// verify prose; that is what review is for.
package docclaims

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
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

// tagOf returns the version part of the pinned default image for a kind.
func tagOf(t *testing.T, kind contract.TestKind) string {
	t.Helper()
	ref, ok := runnerimages.Default(kind)
	if !ok {
		t.Fatalf("%s has no default image", kind)
	}
	// Defaults are pinned by digest (repo:tag@sha256:...); the docs quote the tag.
	ref, _, _ = strings.Cut(ref, "@")
	i := strings.LastIndex(ref, ":")
	return ref[i+1:]
}

var numberWords = map[int]string{
	10: "Ten", 11: "Eleven", 12: "Twelve", 13: "Thirteen", 14: "Fourteen",
	15: "Fifteen", 16: "Sixteen", 17: "Seventeen", 18: "Eighteen", 19: "Nineteen",
	20: "Twenty",
}

// README's test-kind table lists exactly the kinds that have a default image,
// and its count of them is the table's size.
func TestReadmeKindTableMatchesTheDefaults(t *testing.T) {
	readme := read(t, "README.md")
	defaults := runnerimages.All()

	start := strings.Index(readme, "## Test kinds")
	end := strings.Index(readme, "## Heterogeneity")
	if start < 0 || end < start {
		t.Fatal("README.md: cannot find the Test kinds section")
	}
	section := readme[start:end]

	rowKind := regexp.MustCompile("(?m)^\\| `([a-z0-9-]+)` \\|")
	listed := map[string]bool{}
	for _, m := range rowKind.FindAllStringSubmatch(section, -1) {
		listed[m[1]] = true
	}
	for k := range defaults {
		if !listed[string(k)] {
			t.Errorf("README.md: kind %q has a default image but no row in the Test kinds table", k)
		}
	}
	for k := range listed {
		if _, ok := defaults[contract.TestKind(k)]; !ok {
			t.Errorf("README.md: the Test kinds table lists %q, which has no default image (pkg/runnerimages)", k)
		}
	}

	word, ok := numberWords[len(defaults)]
	if !ok {
		t.Fatalf("add %d to numberWords", len(defaults))
	}
	if want := "**" + word + " kinds have a published, public default runner image**"; !strings.Contains(section, want) {
		t.Errorf("README.md should say %q: pkg/runnerimages has %d defaults", want, len(defaults))
	}
}

// README names every built-in kind that has no default image, and no other.
func TestReadmeNamesTheKindsWithoutADefault(t *testing.T) {
	readme := read(t, "README.md")
	i := strings.Index(readme, "more built-in kinds have a runner in the tree")
	if i < 0 {
		t.Fatal("README.md: cannot find the paragraph listing kinds without a default image")
	}
	para := readme[i:]
	para = para[:strings.Index(para, "\n\n")]

	var want []string
	for _, k := range runnerimages.WithoutDefault() {
		if k != contract.KindCustom {
			want = append(want, string(k))
		}
	}
	for _, k := range want {
		if !strings.Contains(para, "`"+k+"`") {
			t.Errorf("README.md: %q has no default image but is not named in the paragraph on kinds without one", k)
		}
	}
	if word, ok := numberWords[len(want)]; ok && !strings.Contains(readme, word+" more built-in kinds") {
		t.Errorf("README.md should say %q more built-in kinds", word)
	}
	for k := range runnerimages.All() {
		if strings.Contains(para, "`"+string(k)+"`") {
			t.Errorf("README.md lists %q among the kinds without a default image, but it has one", k)
		}
	}
}

// Every built-in kind has a row in the roadmap's test matrix.
func TestRoadmapMatrixCoversEveryBuiltInKind(t *testing.T) {
	roadmap := read(t, "docs/roadmap.md")
	start := strings.Index(roadmap, "## The test matrix")
	if start < 0 {
		t.Fatal("docs/roadmap.md: cannot find the test matrix")
	}
	matrix := roadmap[start:]
	for _, k := range contract.BuiltInKinds {
		if !strings.Contains(matrix, "| `"+string(k)+"` |") {
			t.Errorf("docs/roadmap.md: the test matrix has no row for built-in kind %q", k)
		}
	}
}

// The NVIDIA page once said power-swing was planned and unwritten, while
// runners/power-swing existed.
func TestNvidiaPageDoesNotCallPowerSwingUnwritten(t *testing.T) {
	doc := read(t, "docs/vendors/nvidia.md")
	if strings.Contains(doc, "Planned, not written: `power-swing`") {
		t.Error("docs/vendors/nvidia.md says power-swing is not written; runners/power-swing exists")
	}
	if _, err := os.Stat(filepath.Join("..", "..", "runners", "power-swing")); err != nil {
		t.Fatalf("runners/power-swing: %v", err)
	}
	if !strings.Contains(doc, "| `power-swing` |") {
		t.Error("docs/vendors/nvidia.md: no coverage row for power-swing")
	}
}

// Tags quoted in prose are the pins. A tag in a doc that has drifted from
// pkg/runnerimages is a claim about what ships that is no longer true.
func TestQuotedTagsAreThePins(t *testing.T) {
	cases := []struct {
		file, snippet string
		kind          contract.TestKind
	}{
		{"docs/verifying-images.md", "glimmer-burnin-compute-smoke:%s", contract.KindComputeSmoke},
		{"README.md", "`v0.9.0` (now `%s`)", contract.KindNCCL},
	}
	for _, c := range cases {
		want := fmt.Sprintf(c.snippet, tagOf(t, c.kind))
		if !strings.Contains(read(t, c.file), want) {
			t.Errorf("%s should contain %q (the pinned default for %s)", c.file, want, c.kind)
		}
	}
}

// The operator version the docs show is the chart's appVersion.
func TestDocsShowTheCurrentOperatorVersion(t *testing.T) {
	chart := read(t, "deploy/charts/glimmer-burnin/Chart.yaml")
	m := regexp.MustCompile(`(?m)^appVersion: "(v[0-9.]+)"`).FindStringSubmatch(chart)
	if m == nil {
		t.Fatal("Chart.yaml: no appVersion")
	}
	for _, f := range []string{"docs/verifying-images.md", "deploy/charts/glimmer-burnin/README.md"} {
		doc := read(t, f)
		if !strings.Contains(doc, m[1]) {
			t.Errorf("%s does not mention the current operator version %s", f, m[1])
		}
		for _, old := range regexp.MustCompile(`glimmer-burnin(?:/|:)(v[0-9]+\.[0-9]+\.[0-9]+)`).FindAllStringSubmatch(doc, -1) {
			if old[1] != m[1] {
				t.Errorf("%s names operator version %s, want %s", f, old[1], m[1])
			}
		}
	}
}

// README's GPU coverage row for the soak family matches the Dockerfiles it
// describes, and the compute-smoke and nccl defaults are what it says.
func TestReadmeArchListsMatchTheDockerfiles(t *testing.T) {
	readme := read(t, "README.md")
	if !strings.Contains(readme, "cubins for sm_80 / sm_90 / sm_100 / sm_120 / sm_121 + PTX") {
		t.Fatal("README.md: the soak-family GPU coverage row moved; update this test")
	}
	for _, dir := range []string{"clockprobe", "thermal-soak", "gpu-burn"} {
		df := read(t, "runners/"+dir+"/Dockerfile")
		for _, sm := range []string{"80", "90", "100", "120", "121"} {
			if !strings.Contains(df, "arch=compute_"+sm+",code=sm_"+sm) {
				t.Errorf("runners/%s/Dockerfile lacks sm_%s, which README.md claims", dir, sm)
			}
		}
		if !strings.Contains(df, "code=compute_121") {
			t.Errorf("runners/%s/Dockerfile has no PTX fallback, which README.md claims", dir)
		}
	}

	cs := read(t, "runners/compute-smoke/Dockerfile")
	for _, want := range []string{"arm64 → sm_121a", "amd64 → sm_120a"} {
		if !strings.Contains(cs, want) {
			t.Errorf("runners/compute-smoke/Dockerfile no longer says %q", want)
		}
	}
	if !strings.Contains(readme, "Defaults `sm_121a` on arm64, `sm_120a` on amd64") {
		t.Error("README.md: compute-smoke default arch sentence changed; update this test")
	}
	nccl := read(t, "runners/nccl/Dockerfile")
	for _, want := range []string{"compute_121,code=sm_121", "compute_90,code=sm_90"} {
		if !strings.Contains(nccl, want) {
			t.Errorf("runners/nccl/Dockerfile lost its default %q, which README.md claims", want)
		}
	}
	if !strings.Contains(readme, "Defaults `sm_121` on arm64, `sm_90` on amd64") {
		t.Error("README.md: nccl default arch sentence changed; update this test")
	}
}

// soak_core.cuh is one file in runners/common (#693), COPYd --from=common by
// every runner that runs the engine, and its header names all of them. (That
// each soak runner takes it is checked in runners/thermal-soak; this checks
// that the prose tells the truth about who carries it.)
func TestSoakCoreHeaderNamesEveryCopy(t *testing.T) {
	var copies []string
	runners, err := os.ReadDir(filepath.Join("..", "..", "runners"))
	if err != nil {
		t.Fatal(err)
	}
	takes := regexp.MustCompile(`(?m)^\s*COPY\s+--from=common\s.*\bsoak_core\.cuh\b`)
	for _, e := range runners {
		df, err := os.ReadFile(filepath.Join("..", "..", "runners", e.Name(), "Dockerfile"))
		if err == nil && takes.Match(df) {
			copies = append(copies, e.Name())
		}
	}
	sort.Strings(copies)
	if len(copies) < 3 {
		t.Fatalf("expected at least three runners carrying soak_core.cuh, found %v", copies)
	}
	hdr := read(t, "runners/common/soak_core.cuh")
	i := strings.Index(hdr, "SHARED FILE")
	if i < 0 || len(hdr) < i+700 {
		t.Fatalf("runners/common/soak_core.cuh: no SHARED FILE note")
	}
	note := hdr[i : i+700]
	for _, name := range copies {
		if !strings.Contains(note, "runners/"+name+"/") {
			t.Errorf("runners/common/soak_core.cuh: the SHARED FILE note does not name runners/%s/", name)
		}
	}
}

// The default-image table moved out of internal/controller/pods.go and its old
// name, defaultRunnerImages, no longer exists. A doc that cites it sends the
// reader to nothing.
func TestNoDocCitesTheRetiredImageTable(t *testing.T) {
	var files []string
	for _, pat := range []string{"README.md", "CLAUDE.md", "CONTRIBUTING.md", "docs/*.md", "docs/*/*.md", "runners/*/README.md"} {
		m, err := filepath.Glob(filepath.Join("..", "..", pat))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "defaultRunnerImages") {
			t.Errorf("%s cites defaultRunnerImages; the table is `defaults` in pkg/runnerimages/images.go", f)
		}
	}
}

// A runner README must not say its kind has no default image when it has one.
func TestRunnerReadmesAgreeWithTheDefaultsTable(t *testing.T) {
	phrases := []string{"has no entry in", "Not published yet", "there is no entry"}
	for kind := range runnerimages.All() {
		rel := "runners/" + string(kind) + "/README.md"
		data, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			continue // a kind may not have a README of its own
		}
		for _, p := range phrases {
			if strings.Contains(string(data), p) {
				t.Errorf("%s says %q, but %s has a published default image", rel, p, kind)
			}
		}
	}
}

// Relative links in the quick start and the design pages resolve.
func TestQuickstartAndDesignLinksResolve(t *testing.T) {
	link := regexp.MustCompile(`\]\(([^)#\s]+)(#[^)]*)?\)`)
	files, _ := filepath.Glob(filepath.Join("..", "..", "docs", "design", "*.md"))
	files = append(files, filepath.Join("..", "..", "docs", "quickstart.md"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range link.FindAllStringSubmatch(string(data), -1) {
			if strings.Contains(m[1], "://") {
				continue
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(f), m[1])); err != nil {
				t.Errorf("%s: link %q does not resolve", f, m[1])
			}
		}
	}
}
