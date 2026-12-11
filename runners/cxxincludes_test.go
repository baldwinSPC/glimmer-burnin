// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A C++ runner's Dockerfile copies its sources into the build stage by name,
// one COPY per file or several per line. A shared header that a source starts
// to #include, but that the Dockerfile does not copy, builds fine on a
// developer's machine and in `make test` (which compile in the runner's own
// directory) and fails only in the image build, which needs a CUDA or ROCm
// toolchain and runs on few pull requests. This catches it from source.
//
// The check follows includes transitively from every file the Dockerfile
// copies, and only for quoted includes that name a file in the runner's own
// directory: a quoted include of a toolchain header (cutlass/..., rccl/...)
// does not exist here and is not this test's business.

var (
	cxxLocalInclude = regexp.MustCompile(`(?m)^\s*#\s*include\s+"([^"]+)"`)
	dockerCopy      = regexp.MustCompile(`(?m)^\s*COPY\s+(.+)$`)
)

func TestEveryIncludedHeaderIsCopiedIntoTheImage(t *testing.T) {
	checked := 0
	for _, dir := range runnerDirs(t) {
		if dirHasGoSources(t, dir) {
			continue
		}
		df, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		copied := map[string]bool{}
		for _, m := range dockerCopy.FindAllStringSubmatch(string(df), -1) {
			fields := strings.Fields(m[1])
			if len(fields) < 2 || strings.HasPrefix(fields[0], "--from") {
				continue
			}
			for _, f := range fields[:len(fields)-1] {
				if strings.HasPrefix(f, "--") {
					continue
				}
				copied[filepath.Clean(f)] = true
			}
		}
		if len(copied) == 0 {
			continue
		}

		// Walk the include graph from every copied source.
		queue := make([]string, 0, len(copied))
		for f := range copied {
			queue = append(queue, f)
		}
		seen := map[string]bool{}
		for len(queue) > 0 {
			f := queue[0]
			queue = queue[1:]
			if seen[f] {
				continue
			}
			seen[f] = true
			src, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil {
				continue // a COPY of a directory or a generated file
			}
			for _, m := range cxxLocalInclude.FindAllStringSubmatch(string(src), -1) {
				inc := filepath.Clean(filepath.Join(filepath.Dir(f), m[1]))
				if _, err := os.Stat(filepath.Join(dir, inc)); err != nil {
					continue // a toolchain header, not one of this runner's files
				}
				checked++
				if !copied[inc] {
					t.Errorf("runners/%s/%s includes %q, but the Dockerfile does not COPY it into the build "+
						"stage: the image build would fail where nothing else can see it", dir, f, m[1])
				}
				queue = append(queue, inc)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no local #include was checked; the walk found nothing, which cannot be right")
	}
}
