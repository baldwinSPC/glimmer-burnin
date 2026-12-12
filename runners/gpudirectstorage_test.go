// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestGPUDirectStorageNeverBundlesCuFile holds the licensing decision the
// gpudirect-storage runner is built around (#944).
//
// cuFile (libcufile) is an NVIDIA redistributable under the CUDA Toolkit EULA,
// and runner images ship none. The runner therefore compiles against cufile.h
// at build time only and dlopen()s the HOST's libcufile from a hostPaths mount.
// Every way that could quietly regress is a build that still succeeds: link
// -lcufile and the image needs the library; COPY it in and the image ships it;
// drop libcufile from the ldd guard and nothing notices either. So all three
// are refused here, and the dlopen path is required to exist.
func TestGPUDirectStorageNeverBundlesCuFile(t *testing.T) {
	raw, err := os.ReadFile("gpudirect-storage/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	df := string(raw)

	guard := regexp.MustCompile(`(?m)^RUN ldd .*\n\s*&& ! grep -qiE '([^']+)'`).FindStringSubmatch(df)
	if guard == nil {
		t.Fatal("gpudirect-storage/Dockerfile has no `ldd ... && ! grep -qiE '...'` guard; the build must refuse an NVIDIA .so in the binary's dependencies")
	}
	for _, lib := range []string{"libcufile", "libcud(art|a)", "libnv"} {
		if !strings.Contains(guard[1], lib) {
			t.Errorf("the ldd guard %q no longer refuses %s", guard[1], lib)
		}
	}

	for _, line := range strings.Split(df, "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") {
			continue
		}
		if strings.Contains(code, "-lcufile") {
			t.Errorf("gpudirect-storage/Dockerfile links libcufile (%q); the host's library is dlopen()ed, never linked", code)
		}
		if strings.HasPrefix(code, "COPY") && strings.Contains(strings.ToLower(code), "cufile") {
			t.Errorf("gpudirect-storage/Dockerfile copies a cuFile artifact into an image (%q); runner images ship no NVIDIA redistributable", code)
		}
	}

	src, err := os.ReadFile("gpudirect-storage/gpudirect_storage.cu")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if !strings.Contains(s, "dlopen(") {
		t.Error("gpudirect_storage.cu no longer dlopen()s libcufile; without that the binary must link it, and the image would need to ship it")
	}
	// No silent fallback: compatibility mode is a host bounce buffer.
	for _, want := range []string{
		"CUFILE_PARAM_PROPERTIES_ALLOW_COMPAT_MODE, false",
		"CUFILE_PARAM_FORCE_COMPAT_MODE, false",
		"directPathRefusal(",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("gpudirect_storage.cu no longer contains %q; the runner must disable cuFile's compatibility mode and refuse when it cannot", want)
		}
	}
}
