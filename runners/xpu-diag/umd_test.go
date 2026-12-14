// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeUMD writes empty files named like the libraries into a scratch
// directory, leaving out the ones named in omit.
func fakeUMD(t *testing.T, omit ...string) string {
	t.Helper()
	dir := t.TempDir()
	skip := map[string]bool{}
	for _, o := range omit {
		skip[o] = true
	}
	for _, c := range umdComponents {
		if skip[c.file] {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, c.file), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMissingUMDNamesTheMissingLibrary(t *testing.T) {
	for _, c := range umdComponents {
		t.Run(c.file, func(t *testing.T) {
			got := missingUMD([]string{fakeUMD(t, c.file)})
			if len(got) != 1 || !strings.HasPrefix(got[0], c.file+" (") {
				t.Fatalf("missingUMD = %q, want exactly %s", got, c.file)
			}
		})
	}
	if got := missingUMD([]string{fakeUMD(t)}); len(got) != 0 {
		t.Fatalf("complete stack reported missing %q", got)
	}
	if got := missingUMD([]string{filepath.Join(t.TempDir(), "no-such-dir")}); len(got) != len(umdComponents) {
		t.Fatalf("an unreadable directory must count as empty, got %q", got)
	}
}

func TestMissingUMDDanglingSymlinkIsMissing(t *testing.T) {
	dir := fakeUMD(t, "libze_intel_gpu.so.1")
	if err := os.Symlink("libze_intel_gpu.so.1.0.0", filepath.Join(dir, "libze_intel_gpu.so.1")); err != nil {
		t.Skip("symlinks unavailable: ", err)
	}
	if got := missingUMD([]string{dir}); len(got) != 1 {
		t.Fatalf("a dangling soname link must count as missing, got %q", got)
	}
}

func TestSearchDirsHonourLDLibraryPathThenOverrideReplacesDefaults(t *testing.T) {
	env := map[string]string{"LD_LIBRARY_PATH": "/opt/a::/opt/b"}
	get := func(k string) string { return env[k] }

	got := umdSearchDirs(get)
	if got[0] != "/opt/a" || got[1] != "/opt/b" || got[len(got)-1] != defaultUMDDirs[len(defaultUMDDirs)-1] {
		t.Fatalf("LD_LIBRARY_PATH first then defaults, got %v", got)
	}

	env["BURNIN_XPU_UMD_DIRS"] = "/scratch"
	got = umdSearchDirs(get)
	if strings.Join(got, ",") != "/opt/a,/opt/b,/scratch" {
		t.Fatalf("override must replace the defaults, got %v", got)
	}
}

func TestExplainNoResultMissingLibraryComesFirstAndKeepsTheOriginalReason(t *testing.T) {
	dirs := []string{fakeUMD(t, "libze_intel_gpu.so.1")}
	got := explainNoResult("xpu-smi diag produced no output", dirs, "", "")
	for _, want := range []string{"zeInit cannot succeed", "libze_intel_gpu.so.1", "libze-intel-gpu1", "xpu-smi diag produced no output"} {
		if !strings.Contains(got, want) {
			t.Errorf("reason %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "libze_loader.so.1") {
		t.Errorf("reason %q names a library that is present", got)
	}
}

func TestExplainNoResultWithStackPresentReportsAnExplicitZeInitFailure(t *testing.T) {
	dirs := []string{fakeUMD(t)}
	got := explainNoResult("base", dirs, "", "xpu-smi: zeInit failed: ZE_RESULT_ERROR_UNINITIALIZED\nmore")
	if !strings.Contains(got, "zeInit failed with the user-mode driver present") ||
		!strings.Contains(got, "ZE_RESULT_ERROR_UNINITIALIZED") || strings.Contains(got, "\n") {
		t.Fatalf("unexpected reason %q", got)
	}
}

func TestExplainNoResultWithStackPresentAndNoZeInitTextIsUnchanged(t *testing.T) {
	// The fail-closed direction: a stack that is present and an xpu-smi that
	// said nothing about zeInit must not be relabelled as a driver problem.
	if got := explainNoResult("device not found", []string{fakeUMD(t)}, "{}", "some other error"); got != "device not found" {
		t.Fatalf("reason was rewritten to %q", got)
	}
}
