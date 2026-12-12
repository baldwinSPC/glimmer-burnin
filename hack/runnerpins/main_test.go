package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	fixtureRun = "https://github.com/baldwinSPC/glimmer-burnin/actions/runs/1000"
	digestN    = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digestR    = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// copyTree copies testdata/<from> into a fresh directory.
func copyTree(t *testing.T, from string) string {
	t.Helper()
	dst := t.TempDir()
	for _, rel := range []string{"pkg/runnerimages/images.go", "docs/compatibility.md", "docs/verifying-images.md"} {
		data, err := os.ReadFile(filepath.Join("testdata", from, rel))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, rel), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The fixture publish: nccl (a digest-pinned default), compute-smoke-rocm (a
// tag-only vendor default whose name extends compute-smoke's) and xpu-diag
// (no default at all). The rewritten tree must equal testdata/want exactly.
func TestRewriteMatchesTheFixture(t *testing.T) {
	root := copyTree(t, "root")
	body := filepath.Join(t.TempDir(), "body.md")
	var out bytes.Buffer
	if err := run(options{root: root, published: "testdata/published", body: body}, &out); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"pkg/runnerimages/images.go", "docs/compatibility.md", "docs/verifying-images.md"} {
		if got, want := read(t, filepath.Join(root, rel)), read(t, filepath.Join("testdata", "want", rel)); got != want {
			t.Errorf("%s:\n got:\n%s\nwant:\n%s", rel, got, want)
		}
	}
	b := read(t, body)
	for _, want := range []string{
		"| `nccl` | `v0.9.1@sha256:aaaa",
		"| `v0.9.2` | `" + digestN + "` | [run](" + fixtureRun + ") |",
		"| `compute-smoke-rocm` | `v0.1.0` | `v0.2.0` | `" + digestR + "` |",
		"- `xpu-diag` (`ghcr.io/baldwinspc/glimmer-burnin-xpu-diag:v0.1.0@sha256:3333",
		"<!-- runner-pin: nccl " + fixtureRun + " -->",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("body lacks %q:\n%s", want, b)
		}
	}
	if strings.Contains(b, "| `compute-smoke` |") {
		t.Errorf("body lists compute-smoke, which this publish did not touch:\n%s", b)
	}
	if !strings.Contains(out.String(), "xpu-diag: published") {
		t.Errorf("stdout does not report the runner with no default:\n%s", out.String())
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	root := copyTree(t, "root")
	body := filepath.Join(t.TempDir(), "body.md")
	var out bytes.Buffer
	if err := run(options{root: root, published: "testdata/published", body: body, dryRun: true}, &out); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"pkg/runnerimages/images.go", "docs/compatibility.md", "docs/verifying-images.md"} {
		if read(t, filepath.Join(root, rel)) != read(t, filepath.Join("testdata", "root", rel)) {
			t.Errorf("dry run modified %s", rel)
		}
	}
	if _, err := os.Stat(body); !os.IsNotExist(err) {
		t.Errorf("dry run wrote the body file (stat err %v)", err)
	}
	for _, want := range []string{"nccl: ghcr.io/baldwinspc/glimmer-burnin-nccl:v0.9.1@", "--- pull request body ---", "dry run: no file written"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry-run output lacks %q:\n%s", want, out.String())
		}
	}
}

// A second run of the same publish changes nothing: the job then opens no
// pull request.
func TestASecondIdenticalRunIsANoOp(t *testing.T) {
	root := copyTree(t, "want")
	var out bytes.Buffer
	if err := run(options{root: root, published: "testdata/published"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no default pin changed") {
		t.Errorf("want no change, got:\n%s", out.String())
	}
	for _, rel := range []string{"pkg/runnerimages/images.go", "docs/compatibility.md", "docs/verifying-images.md"} {
		if read(t, filepath.Join(root, rel)) != read(t, filepath.Join("testdata", "want", rel)) {
			t.Errorf("a no-op run modified %s", rel)
		}
	}
}

// A run that updates an open pull request keeps the earlier runners' rows and
// links: the body is computed against the target branch, not the PR branch.
func TestUpdatingAPullRequestKeepsEarlierRuns(t *testing.T) {
	src := read(t, "testdata/root/pkg/runnerimages/images.go")
	first, _, _ := RewritePins(src, []Record{rec("nccl", "v0.9.2", digestN, "https://github.com/o/r/actions/runs/1")})
	prev := Body(src, first, []Record{rec("nccl", "v0.9.2", digestN, "https://github.com/o/r/actions/runs/1")}, nil, "")

	second := []Record{rec("compute-smoke", "v0.7.5", digestR, "https://github.com/o/r/actions/runs/2")}
	head, changed, _ := RewritePins(first, second)
	if len(changed) != 1 || changed[0].Runner != "compute-smoke" {
		t.Fatalf("changed = %+v", changed)
	}
	b := Body(src, head, second, nil, prev)
	for _, want := range []string{
		"| `nccl` | `v0.9.1@sha256:aaaa",
		"[run](https://github.com/o/r/actions/runs/1)",
		"| `compute-smoke` | `v0.7.0@sha256:bbbb",
		"[run](https://github.com/o/r/actions/runs/2)",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("updated body lacks %q:\n%s", want, b)
		}
	}
}

func rec(runner, tag, digest, run string) Record {
	return Record{Runner: runner, Image: "ghcr.io/baldwinspc/glimmer-burnin-" + runner, Tag: tag, Digest: digest, Verification: verifiedMode, RunURL: run}
}

// Anything that is not a hardware-verified, digest-pinned publish of the
// runner it names stops the run before any file is touched.
func TestBadRecordsAreRefusedAndNothingIsWritten(t *testing.T) {
	good := rec("nccl", "v0.9.2", digestN, fixtureRun)
	cases := map[string]func(r *Record){
		"unverified mode":        func(r *Record) { r.Verification = "unverified-on-hardware" },
		"unverified tag":         func(r *Record) { r.Tag = "v0.9.2-unverified" },
		"unverified tag, caps":   func(r *Record) { r.Tag = "v0.9.2-UNVERIFIED" },
		"latest":                 func(r *Record) { r.Tag = "latest" },
		"no digest":              func(r *Record) { r.Digest = "" },
		"short digest":           func(r *Record) { r.Digest = "sha256:abc" },
		"image for another kind": func(r *Record) { r.Image = "ghcr.io/baldwinspc/glimmer-burnin-gpu-burn" },
		"foreign registry":       func(r *Record) { r.Image = "docker.io/baldwinspc/glimmer-burnin-nccl" },
		"path in runner":         func(r *Record) { r.Runner = "../nccl" },
		"no run url":             func(r *Record) { r.RunURL = "" },
		"quote in run url":       func(r *Record) { r.RunURL = fixtureRun + `"` },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := good
			mutate(&r)
			dir := t.TempDir()
			// One good record next to the bad one: it must not be applied either.
			writeRecord(t, dir, "a", rec("compute-smoke", "v0.7.5", digestR, fixtureRun))
			writeRecord(t, dir, "b", r)
			root := copyTree(t, "root")
			if err := run(options{root: root, published: dir}, &bytes.Buffer{}); err == nil {
				t.Fatal("accepted")
			}
			if read(t, filepath.Join(root, imagesFile)) != read(t, filepath.Join("testdata", "root", imagesFile)) {
				t.Error("a refused run still rewrote images.go")
			}
		})
	}
}

func TestDuplicateAndUnknownFieldsAreRefused(t *testing.T) {
	dir := t.TempDir()
	writeRecord(t, dir, "a", rec("nccl", "v0.9.2", digestN, fixtureRun))
	writeRecord(t, dir, "b", rec("nccl", "v0.9.3", digestR, fixtureRun))
	if _, err := LoadRecords(dir); err == nil || !strings.Contains(err.Error(), "second record") {
		t.Errorf("duplicate runner: err = %v", err)
	}

	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.json"), []byte(`{"runner":"nccl","mode":"verified"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRecords(dir); err == nil {
		t.Error("unknown field accepted")
	}

	if err := run(options{root: copyTree(t, "root"), published: t.TempDir()}, &bytes.Buffer{}); err == nil {
		t.Error("no records accepted")
	}
}

func writeRecord(t *testing.T, dir, name string, r Record) {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name, "published.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The real table: every default is found by the literal the rewriter uses, so
// a publish of any defaulted runner rewrites exactly its own pin. Run against
// a copy of the repository's own files, in dry-run and for real.
func TestTheRealTableIsRewrittenOneRunnerAtATime(t *testing.T) {
	repo := filepath.Join("..", "..")
	root := t.TempDir()
	for _, rel := range []string{imagesFile, compatFile, verifyFile} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(read(t, filepath.Join(repo, rel))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := read(t, filepath.Join(root, imagesFile))
	lits := literalsByImage(src)
	if len(lits) < 10 {
		t.Fatalf("found %d pinned images in %s; the literal pattern no longer matches the table", len(lits), imagesFile)
	}
	for image := range lits {
		runner := imageName.FindStringSubmatch(image)[1]
		r := Record{Runner: runner, Image: image, Tag: "v99.0.0", Digest: digestN, Verification: verifiedMode, RunURL: fixtureRun}
		head, changed, missing := RewritePins(src, []Record{r})
		if len(changed) != 1 || len(missing) != 0 {
			t.Errorf("%s: changed %d, missing %d", runner, len(changed), len(missing))
			continue
		}
		if n := strings.Count(head, r.Ref()); n != 1 {
			t.Errorf("%s: new pin appears %d times, want 1", runner, n)
		}
		// Exactly one line differs.
		a, b := strings.Split(src, "\n"), strings.Split(head, "\n")
		diff := 0
		for i := range a {
			if a[i] != b[i] {
				diff++
			}
		}
		if diff != 1 {
			t.Errorf("%s: %d lines changed, want 1", runner, diff)
		}
		// The defaults table does not list the vendor defaults; a runner the
		// doc does not name is not an error here.
		compat := read(t, filepath.Join(root, compatFile))
		if strings.Contains(compat, "`"+image+":"+changed[0].OldTag+"`") &&
			!strings.Contains(RewriteDocs(compat, changed), "`"+image+":v99.0.0`") {
			t.Errorf("%s: docs/compatibility.md row not moved to the new tag", runner)
		}
	}
}

// The merge leg's record step, run as the workflow runs it, writes exactly
// the record this program accepts: the two halves cannot drift apart.
func TestTheWorkflowRecordIsWhatThisProgramReads(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	var w struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `yaml:"name"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(read(t, filepath.Join("..", "..", ".github", "workflows", "publish-runner.yml"))), &w); err != nil {
		t.Fatal(err)
	}
	script := ""
	for _, s := range w.Jobs["merge"].Steps {
		if s.Name == "Record what this runner published" {
			script = s.Run
			if s.Env["OUT_DIR"] == "" {
				t.Fatal("the record step no longer takes OUT_DIR")
			}
		}
	}
	if script == "" {
		t.Fatal("publish-runner.yml merge job has no record step")
	}
	out := filepath.Join(t.TempDir(), "published_nccl")
	cmd := exec.Command(bash, "-c", script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"OUT_DIR=" + out,
		"KIND=nccl",
		"IMAGE=ghcr.io/baldwinspc/glimmer-burnin-nccl",
		"REF=ghcr.io/baldwinspc/glimmer-burnin-nccl:v0.9.2",
		"DIGEST=" + digestN,
		"VERIFICATION=hardware-verified",
		"RUN_URL=" + fixtureRun,
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	recs, err := LoadRecords(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	want := rec("nccl", "v0.9.2", digestN, fixtureRun)
	if len(recs) != 1 || recs[0] != want {
		t.Errorf("records = %+v, want [%+v]", recs, want)
	}
}
