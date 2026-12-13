// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// runners/common is the ONE copy of the C++ sources several runners share
// (#693). Each runner image is still built from its own directory, and reaches
// runners/common through a BuildKit named context: ci.yml's runner-images job
// and publish-runner.yml both pass `common=runners/common`, and a Dockerfile
// takes a shared header with `COPY --from=common <file> /src/...`. The header
// lands at the same path in the build stage that its per-runner copy used to,
// so no source changed when the copies were deleted.
//
// The helpers here are how a test asks "does this runner carry X" now that the
// answer can be "yes, from runners/common": a file a runner's Dockerfile COPYs
// from the shared tree is part of that runner's sources exactly as a file in
// its own directory is.

// commonDir is the shared source tree, relative to runners/.
const commonDir = "common"

// commonCopy matches a Dockerfile line taking files from the named context.
var commonCopy = regexp.MustCompile(`(?m)^\s*COPY\s+--from=common\s+(.+)$`)

// commonFiles lists the files runners/<dir>/Dockerfile COPYs from
// runners/common, as paths relative to runners/common (e.g. "kmsg/kmsg_watch.h").
// A runner with no Dockerfile, or none of those lines, carries nothing shared.
func commonFiles(dir string) map[string]bool {
	df, err := os.ReadFile(filepath.Join(dir, "Dockerfile")) //nolint:gosec // a path under runners/
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, m := range commonCopy.FindAllStringSubmatch(string(df), -1) {
		fields := strings.Fields(m[1])
		for _, f := range fields[:len(fields)-1] {
			out[filepath.ToSlash(filepath.Clean(f))] = true
		}
	}
	return out
}

// runnerFile resolves a file a runner carries: its own copy if it has one,
// otherwise the shared one when its Dockerfile COPYs it from runners/common.
// ok is false when the runner carries no such file at all.
func runnerFile(t *testing.T, dir, rel string) (path string, ok bool) {
	t.Helper()
	own := filepath.Join(dir, rel)
	if _, err := os.Stat(own); err == nil {
		return own, true
	}
	if commonFiles(dir)[filepath.ToSlash(rel)] {
		return filepath.Join(commonDir, rel), true
	}
	return "", false
}

// readRunnerSource reads a file a runner carries (see runnerFile).
func readRunnerSource(t *testing.T, dir, rel string) ([]byte, error) {
	t.Helper()
	p, ok := runnerFile(t, dir, rel)
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: filepath.Join(dir, rel), Err: fs.ErrNotExist}
	}
	return os.ReadFile(p) //nolint:gosec // a path under runners/
}

// runnerSourceFiles lists every file a runner's sources are made of: each file
// under its own directory (recursively), then each file it COPYs from
// runners/common. The result is paths relative to runners/, sorted.
func runnerSourceFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking runners/%s: %v", dir, err)
	}
	for f := range commonFiles(dir) {
		out = append(out, filepath.Join(commonDir, f))
	}
	sort.Strings(out)
	return out
}

// TestSharedTreeIsWiredIntoEveryBuild holds the three ends of the named context
// together. A Dockerfile naming a file runners/common does not have fails only
// in an image build; a workflow that stopped passing the context fails every
// C++ runner's build at once, with "pull access denied for common".
func TestSharedTreeIsWiredIntoEveryBuild(t *testing.T) {
	used := 0
	for _, d := range runnerDirs(t) {
		for f := range commonFiles(d) {
			used++
			if _, err := os.Stat(filepath.Join(commonDir, f)); err != nil {
				t.Errorf("runners/%s/Dockerfile COPYs %s --from=common, which runners/common does not have", d, f)
			}
		}
		df, _ := os.ReadFile(filepath.Join(d, "Dockerfile")) //nolint:gosec // a path under runners/
		if regexp.MustCompile(`(?im)^\s*FROM\s.*\sAS\s+common\s*$`).Match(df) {
			t.Errorf("runners/%s/Dockerfile names a stage \"common\", which would shadow the shared-source context", d)
		}
	}
	if used == 0 {
		t.Fatal("no runner COPYs anything --from=common; if the shared tree is gone, remove this guard with it")
	}
	for _, wf := range []string{ciWorkflow, publishWorkflow} {
		body, err := os.ReadFile(wf)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "common=runners/common") {
			t.Errorf("%s does not pass the named build context common=runners/common, so every runner "+
				"that COPYs --from=common would fail to build", wf)
		}
	}
}

// TestSharedTreeHasNoOrphansAndNoCopies keeps runners/common the single copy.
//
// A file in runners/common that no Dockerfile takes is dead weight that still
// reads as live code. A runner holding its own file of the same name as a
// shared one is the duplication #693 removed coming back: its Dockerfile could
// COPY either, and the two drift.
func TestSharedTreeHasNoOrphansAndNoCopies(t *testing.T) {
	taken := map[string]bool{}
	for _, d := range runnerDirs(t) {
		for f := range commonFiles(d) {
			taken[f] = true
		}
	}
	err := filepath.WalkDir(commonDir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(commonDir, p)
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, "_test.cc") {
			return nil // a unit test of a shared header, run by cxxtests_test.go
		}
		if filepath.Join(commonDir, rel) == filepath.FromSlash(imageStageScript) {
			return nil // run by ci.yml against the built image, never COPYd into one
		}
		if !taken[rel] {
			t.Errorf("runners/common/%s is COPYd by no runner's Dockerfile; delete it or use it", rel)
		}
		for _, d := range runnerDirs(t) {
			if _, err := os.Stat(filepath.Join(d, rel)); err == nil {
				t.Errorf("runners/%s/%s duplicates runners/common/%s; delete the copy and COPY --from=common", d, rel, rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// topLevelSources lists the files at the top of a runner's sources: those
// directly in its own directory, then those it COPYs from the top of
// runners/common. It is the shared-tree-aware form of os.ReadDir(dir) for a
// sweep that never looked into subdirectories. Paths are relative to runners/.
func topLevelSources(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	var shared []string
	for f := range commonFiles(dir) {
		if !strings.Contains(f, "/") {
			shared = append(shared, filepath.Join(commonDir, f))
		}
	}
	sort.Strings(shared)
	return append(out, shared...)
}

// statRunnerFile is os.Stat for a file a runner carries (see runnerFile): nil
// when the runner has it, in its own directory or from runners/common.
func statRunnerFile(t *testing.T, dir, rel string) error {
	t.Helper()
	if _, ok := runnerFile(t, dir, rel); !ok {
		return &fs.PathError{Op: "stat", Path: filepath.Join(dir, rel) + " (nor COPY --from=common)", Err: fs.ErrNotExist}
	}
	return nil
}

// readCommonFiles reads each file runners/<dir> COPYs from runners/common,
// keyed by its path relative to runners/ (e.g. "common/device_fold.h"),
// through an os.Root on runners/common so a read cannot leave the tree.
func readCommonFiles(dir string) (map[string][]byte, error) {
	files := commonFiles(dir)
	if len(files) == 0 {
		return nil, nil
	}
	root, err := os.OpenRoot(commonDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	out := map[string][]byte{}
	for f := range files {
		b, err := root.ReadFile(f)
		if err != nil {
			return nil, err
		}
		out[filepath.Join(commonDir, f)] = b
	}
	return out, nil
}
