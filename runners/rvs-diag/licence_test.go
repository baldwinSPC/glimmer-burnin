package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The image bundles RVS, and with it obligations: each licence text must
// travel in the image, and NOTICE must say where. The Dockerfile's final stage
// checks the files exist at build time; this keeps the three places that name
// them — the Dockerfile, NOTICE and the vendored text — from drifting apart in
// a change that never builds the image.
func TestTheImageCarriesTheLicenceTextsNoticePromises(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	dockerfile := read("Dockerfile")
	notice := read(filepath.Join("..", "..", "NOTICE"))

	const licDir = "/usr/share/licenses/rocm-validation-suite/"
	if !strings.Contains(dockerfile, "COPY --from=rvsbuild /out/licenses/ "+licDir) {
		t.Errorf("the Dockerfile no longer copies the licence texts to %s", licDir)
	}
	if !strings.Contains(notice, "/usr/share/licenses/rocm-validation-suite") {
		t.Errorf("NOTICE no longer says where rvs-diag's licence texts are")
	}
	for _, f := range []string{
		"LICENSE-rocm-validation-suite-MIT.txt",
		"LICENSE-mem-rocm_memtest-NCSA.txt",
		"LICENSE-babel-rvs_memkernel-NCSA.txt",
		"LICENSE-babel-BabelStream.txt",
		"LICENSE-mxDataGenerator-MIT.txt",
		"libpci-SOURCE.txt",
		"RUNTIME-PACKAGES.txt",
	} {
		// Once where it is produced, once in the final stage's check.
		if n := strings.Count(dockerfile, f); n < 2 {
			t.Errorf("%s: named %d time(s) in the Dockerfile; it must be both produced and checked", f, n)
		}
	}
	for _, fact := range []string{"MIT", "NCSA", "BabelStream", "GPL-2.0-or-later", "libpci3"} {
		if !strings.Contains(notice[strings.Index(notice, "runners/rvs-diag"):], fact) {
			t.Errorf("NOTICE's rvs-diag entry no longer mentions %q", fact)
		}
	}

	bs := read(filepath.Join("licenses", "BabelStream-LICENSE.txt"))
	if !strings.Contains(bs, "Tom Deakin, Simon McIntosh-Smith") || !strings.Contains(bs, "You are free to use this program and/or to redistribute") {
		t.Error("licenses/BabelStream-LICENSE.txt is not the BabelStream licence the babel module's headers refer to")
	}
}
