package invariants

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// CLAUDE.md's Layout section is a claim about the tree, and a claim nobody
// checks is how a file ends up describing a repository that no longer exists
// (#691). Two directions, because each catches a different decay:
//
//   - every path the Layout blocks name exists (a deleted or renamed package
//     leaves a description of nothing), and
//   - every Go package directory under pkg/ and internal/ is named somewhere in
//     CLAUDE.md (a new package nobody wrote down is invisible to the next reader).

// layoutBlock returns the text of the fenced blocks between "## Layout" and the
// next "## " heading.
func layoutBlock(t *testing.T, claude string) string {
	t.Helper()
	start := strings.Index(claude, "\n## Layout")
	if start < 0 {
		t.Fatal("CLAUDE.md has no \"## Layout\" section; this test pins its name")
	}
	rest := claude[start+1:]
	if end := strings.Index(rest[3:], "\n## "); end >= 0 {
		rest = rest[:end+3]
	}
	var out strings.Builder
	inFence := false
	for _, line := range strings.Split(rest, "\n") {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			out.WriteString(line + "\n")
		}
	}
	return out.String()
}

// A layout entry starts in column 0 with a path ending in "/", optionally
// "a|b|c" alternatives under a shared prefix ("config/crd|rbac|manager/").
var layoutEntry = regexp.MustCompile(`^([a-z][a-z0-9_./|-]*/)\s`)

func TestLayoutPathsExist(t *testing.T) {
	block := layoutBlock(t, read(t, "CLAUDE.md"))
	n := 0
	for _, line := range strings.Split(block, "\n") {
		m := layoutEntry.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, p := range expandAlternatives(m[1]) {
			n++
			if st, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(p))); err != nil || !st.IsDir() {
				t.Errorf("CLAUDE.md Layout names %q, which is not a directory in the tree", p)
			}
		}
	}
	if n < 10 {
		t.Fatalf("only %d layout entries parsed; the format changed and this test went blind", n)
	}
}

// expandAlternatives turns "config/crd|rbac/" into config/crd/ and config/rbac/.
func expandAlternatives(p string) []string {
	if !strings.Contains(p, "|") {
		return []string{p}
	}
	trimmed := strings.TrimSuffix(p, "/")
	i := strings.LastIndex(trimmed[:strings.Index(trimmed, "|")], "/")
	prefix := trimmed[:i+1]
	var out []string
	for _, alt := range strings.Split(trimmed[i+1:], "|") {
		out = append(out, prefix+alt+"/")
	}
	return out
}

func TestEveryPublicAndInternalPackageIsInCLAUDEmd(t *testing.T) {
	claude := read(t, "CLAUDE.md")
	for _, root := range []string{"pkg", "internal"} {
		entries, err := os.ReadDir(filepath.Join("..", "..", root))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join("..", "..", root, e.Name())
			if gofiles, _ := filepath.Glob(filepath.Join(dir, "*.go")); len(gofiles) == 0 {
				continue
			}
			want := root + "/" + e.Name()
			if !strings.Contains(claude, want) {
				t.Errorf("%s/ is a package in the tree and CLAUDE.md never mentions %q", want, want)
			}
		}
	}
}
