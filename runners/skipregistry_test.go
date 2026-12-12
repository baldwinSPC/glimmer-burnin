package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

var (
	lineComment  = regexp.MustCompile(`(^|\s)//.*`)
	blockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
)

// printedSkipMarkers is every skip marker a runner directory's CODE can print,
// read from its sources with comments removed. Comments are excluded because the
// shared soak_core.cuh names every sibling's marker in prose ("THERMAL_SOAK |
// GPU_BURN"), and counting those would credit each soak runner with markers it
// cannot print.
func printedSkipMarkers(t *testing.T, dir string) []string {
	t.Helper()
	found := map[string]bool{}
	var suffixes, prefixes []string
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("opening %s: %v", dir, err)
	}
	defer func() { _ = root.Close() }()
	isSource := func(path string) bool {
		switch filepath.Ext(path) {
		case ".go", ".cu", ".cuh", ".cc", ".h":
		default:
			return false
		}
		return !strings.HasSuffix(path, "_test.go") && !strings.HasSuffix(path, "_test.cc")
	}
	scan := func(raw []byte) {
		// Line comments go first and per line, so the `/*markerPrefix=*/"X"`
		// idiom (a block comment that names the field a prefix belongs to) is
		// still visible to markerPrefixesIn; block comments are removed only for
		// the literal scan.
		var lines []string
		for _, l := range strings.Split(string(raw), "\n") {
			lines = append(lines, lineComment.ReplaceAllString(l, ""))
		}
		withBlocks := strings.Join(lines, "\n")
		code := blockComment.ReplaceAllString(withBlocks, "")
		for _, m := range skipMarkerLiteral.FindAllString(code, -1) {
			if looksLikeAMarker(m) {
				found[m] = true
			}
		}
		for _, q := range quotedLiteral.FindAllString(code, -1) {
			if lit := strings.Trim(q, `"`); composedSkipSuffix.MatchString(lit) {
				suffixes = append(suffixes, lit)
			}
		}
		prefixes = append(prefixes, markerPrefixesIn(withBlocks)...)
	}
	err = filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() || !isSource(path) {
			return err
		}
		raw, readErr := readUnder(root, dir, path)
		if readErr != nil {
			return readErr
		}
		scan(raw)
		return nil
	})
	if err != nil {
		t.Fatalf("walking runners/%s: %v", dir, err)
	}
	// The shared sources it COPYs from runners/common print markers too.
	shared, err := readCommonFiles(dir)
	if err != nil {
		t.Fatalf("reading runners/%s's shared sources: %v", dir, err)
	}
	for path, raw := range shared {
		if isSource(path) {
			scan(raw)
		}
	}
	for _, s := range suffixes {
		for _, p := range prefixes {
			found[p+s] = true
		}
	}
	var out []string
	for m := range found {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// TestSkipMarkerRegistryMatchesRunnerSources fails when pkg/runner.SkipMarkers
// and what the runners actually print disagree in EITHER direction. A marker a
// runner prints that the registry lacks would turn that runner's every honest
// skip into an Error; a registry entry no runner prints would let an unrelated
// marker pass as a skip for that kind.
func TestSkipMarkerRegistryMatchesRunnerSources(t *testing.T) {
	printed := map[contract.TestKind]map[string]bool{}
	for _, d := range runnerDirs(t) {
		kind, _ := kindForDir(d)
		k := contract.TestKind(kind)
		if printed[k] == nil {
			printed[k] = map[string]bool{}
		}
		for _, m := range printedSkipMarkers(t, d) {
			printed[k][m] = true
		}
	}
	for k, set := range printed {
		want, ok := runner.SkipMarkers[k]
		if !ok {
			t.Errorf("kind %q has a runner directory but no entry in pkg/runner.SkipMarkers", k)
			continue
		}
		have := map[string]bool{}
		for _, m := range want {
			have[m] = true
			if !set[m] {
				t.Errorf("pkg/runner.SkipMarkers[%q] lists %q, which no runner for that kind prints", k, m)
			}
		}
		for m := range set {
			if !have[m] {
				t.Errorf("a runner for kind %q prints %q, which is missing from pkg/runner.SkipMarkers[%q]; "+
					"every honest skip from it would be recorded as an Error", k, m, k)
			}
		}
	}
	for k := range runner.SkipMarkers {
		if _, ok := printed[k]; !ok {
			t.Errorf("pkg/runner.SkipMarkers has an entry for %q, which has no runner directory", k)
		}
	}
	for _, k := range contract.BuiltInKinds {
		if _, ok := runner.SkipMarkers[k]; !ok {
			t.Errorf("built-in kind %q is missing from pkg/runner.SkipMarkers; with no entry it would accept any marker", k)
		}
	}
}

// readUnder reads a path that filepath.WalkDir produced under dir, through an
// os.Root opened on dir. The walk lists what is in the tree; the read cannot
// leave it, so a symlink in a runner directory that points elsewhere fails the
// scan instead of quietly feeding it someone else's source.
func readUnder(root *os.Root, dir, path string) ([]byte, error) {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return nil, err
	}
	return root.ReadFile(rel)
}
