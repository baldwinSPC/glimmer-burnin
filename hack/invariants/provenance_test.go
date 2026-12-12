package invariants

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// PORTS FROM AN UNLICENSED SOURCE ARE ATTRIBUTED IN NOTICE (#583).
//
// Several packages and runners port methods from a GB10 acceptance toolkit
// that carries no licence. They are permitted only as a recorded exception,
// and only with attribution to its author and repository in NOTICE. The source
// comments name it as "an independent GB10 acceptance toolkit" (or "effort"),
// so that phrase is what this test follows: any file that uses it must be
// listed in NOTICE's entry, and the entry must keep the attribution and the
// permission record. A new port that forgets NOTICE fails here.

const toolkitRepo = "ristoh/dgx-spark-tools"

// The phrase can wrap across comment lines, so it is matched over the text
// with comment markers and whitespace runs collapsed.
var (
	commentMarker = regexp.MustCompile(`(?m)^\s*(//|#|\*)`)
	whitespaceRun = regexp.MustCompile(`\s+`)
	toolkitPhrase = regexp.MustCompile(`(?i)independent GB10 acceptance (toolkit|effort)`)
)

func noticeToolkitEntry(t *testing.T) string {
	t.Helper()
	notice := read(t, "NOTICE")
	start := strings.Index(notice, toolkitRepo+" (https://github.com/"+toolkitRepo+")")
	if start < 0 {
		t.Fatalf("NOTICE has no entry headed %q with its URL", toolkitRepo)
	}
	entry := notice[start:]
	// The entry runs to the next unindented, non-blank line.
	lines := strings.Split(entry, "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "" && !strings.HasPrefix(lines[i], " ") {
			return strings.Join(lines[:i], "\n")
		}
	}
	return entry
}

func TestNoticeRecordsTheToolkitPermission(t *testing.T) {
	entry := noticeToolkitEntry(t)
	for what, must := range map[string]string{
		"the author":                "GitHub user ristoh",
		"that it has no licence":    "NO LICENCE",
		"the permission exception":  "PERMISSION EXCEPTION",
		"the date it was recorded":  "2026-10-21",
		"the condition attached":    "attribution to the author and the repository",
		"#542's verbatim not built": "verbatim",
	} {
		if !strings.Contains(entry, must) {
			t.Errorf("NOTICE's %s entry no longer records %s (looked for %q)", toolkitRepo, what, must)
		}
	}
}

func TestEveryFileThatNamesTheToolkitIsInNotice(t *testing.T) {
	entry := whitespaceRun.ReplaceAllString(noticeToolkitEntry(t), " ")
	root := filepath.Join("..", "..")
	found := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "bin", "testdata", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if rel == "NOTICE" || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		switch filepath.Ext(rel) {
		case ".go", ".cc", ".cu", ".h", ".cuh", ".md", ".py", ".sh":
		default:
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // G122: reads this repository's own checked-out sources
		if err != nil {
			return err
		}
		text := whitespaceRun.ReplaceAllString(commentMarker.ReplaceAllString(string(b), " "), " ")
		if !toolkitPhrase.MatchString(text) {
			return nil
		}
		found++
		if !strings.Contains(entry, rel) {
			t.Errorf("%s says it ports from the GB10 acceptance toolkit, but NOTICE's %s entry "+
				"does not list it. Add it there: the permission to port is conditional on attribution.", rel, toolkitRepo)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == 0 {
		t.Fatal("no file names the toolkit any more; the phrase this test follows has changed, so update it")
	}
}
