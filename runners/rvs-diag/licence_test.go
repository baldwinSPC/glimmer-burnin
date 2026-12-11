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
// them — the Dockerfile and NOTICE — from drifting apart in a change that
// never builds the image.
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
		"LICENSE-mxDataGenerator-MIT.txt",
		"libpci-SOURCE.txt",
		"RUNTIME-PACKAGES.txt",
	} {
		// Once where it is produced, once in the final stage's check.
		if n := strings.Count(dockerfile, f); n < 2 {
			t.Errorf("%s: named %d time(s) in the Dockerfile; it must be both produced and checked", f, n)
		}
	}
	for _, fact := range []string{"MIT", "NCSA", "GPL-2.0-or-later", "libpci3", "babel module is NOT shipped"} {
		if !strings.Contains(notice[strings.Index(notice, "runners/rvs-diag"):], fact) {
			t.Errorf("NOTICE's rvs-diag entry no longer mentions %q", fact)
		}
	}

	// babel is BabelStream code and is deliberately not shipped: the build
	// must remove it and the final stage must check it is gone.
	for _, want := range []string{"rm -f /stage/opt/rocm/lib/rvs/libbabel.so", "sed -i '/^babel:/d'", "libbabel.so must not ship"} {
		if !strings.Contains(dockerfile, want) {
			t.Errorf("the Dockerfile no longer keeps babel out of the image (missing %q)", want)
		}
	}
}
