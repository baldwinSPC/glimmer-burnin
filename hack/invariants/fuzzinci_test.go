package invariants

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A fuzz target CI never runs fuzzes nothing: `go test` without -fuzz runs only
// its seeds. That was the state #691 found — one target, never fuzzed — and it
// recurs the moment someone adds a target without the workflow line. So every
// `func FuzzX` in the repository must appear in ci.yml's fuzz step as exactly
// `go test ./<its package dir> -run '^$' -fuzz '^FuzzX$'`.
func TestEveryFuzzTargetIsFuzzedInCI(t *testing.T) {
	root := filepath.Join("..", "..")
	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	fuzzFunc := regexp.MustCompile(`(?m)^func (Fuzz[A-Za-z0-9_]*)\(f \*testing\.F\)`)

	fsys := os.DirFS(root)
	var found int
	err = fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		rel := filepath.Dir(path)
		for _, m := range fuzzFunc.FindAllStringSubmatch(string(src), -1) {
			found++
			want := "go test ./" + filepath.ToSlash(rel) + " -run '^$' -fuzz '^" + m[1] + "$'"
			if !strings.Contains(string(wf), want) {
				t.Errorf("%s: %s is never fuzzed in CI; add to ci.yml's fuzz step:\n  %s -fuzztime 20s",
					filepath.ToSlash(filepath.Join(rel, filepath.Base(path))), m[1], want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == 0 {
		t.Fatal("found no fuzz targets at all; the scan is broken")
	}
}
