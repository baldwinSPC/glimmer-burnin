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

// fatalKmsgFails is the soak family's fatal-kernel-log verdict: a line the
// signature table classes as hardware damage, on a device under test, exits 1.
var fatalKmsgFails = regexp.MustCompile(`xidFatalOnTest\s*>\s*0\)\s*\{\s*return\s+(soak::)?fail\(`)

// The READMEs said the Xid watch never changes the exit code, while every
// runner carrying the watch fails on a fatal kernel-log event on a device under
// test (#965). The code is right; a README for such a runner must say so, by
// naming the count that drives it.
func TestAFatalKernelLogVerdictIsDocumented(t *testing.T) {
	found := 0
	for _, dir := range runnerDirs(t) {
		srcs, _ := filepath.Glob(filepath.Join(dir, "*.c*"))
		hs, _ := filepath.Glob(filepath.Join(dir, "*.h"))
		fails := false
		for _, p := range append(srcs, hs...) {
			if strings.HasSuffix(p, "_test.cc") {
				continue
			}
			b, err := os.ReadFile(p) //nolint:gosec // a path under runners/
			if err != nil {
				t.Fatal(err)
			}
			if fatalKmsgFails.Match(b) {
				fails = true
				break
			}
		}
		if !fails {
			continue
		}
		found++
		readme, err := os.ReadFile(filepath.Join(dir, "README.md")) //nolint:gosec // a path under runners/
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(readme), "xid_fatal_count") {
			t.Errorf("%s fails on a fatal kernel-log event but its README does not say so (name xid_fatal_count)", dir)
		}
		if strings.Contains(string(readme), "The Xid watch never changes this runner's own exit code") {
			t.Errorf("%s/README.md still says the Xid watch never changes the exit code", dir)
		}
	}
	// thermal-soak, gpu-burn, power-swing and their three -rocm images.
	if found < 6 {
		t.Fatalf("found the fatal kernel-log verdict in %d runners, want at least 6; the pattern no longer matches", found)
	}
}
