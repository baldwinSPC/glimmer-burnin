// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// nccl-rocm ships librccl in its final image, and RCCL is BSD-3-Clause, whose
// second clause requires a binary redistribution to reproduce the notice. The
// build used to look for the word "BSD" (which the three-clause text does not
// contain) and only warn when it found nothing. These checks hold the
// Dockerfile to the fail-closed form: the clauses are asserted, a miss exits
// non-zero, and the text is copied into the final stage's /licenses.
func TestNCCLRocmShipsRCCLLicenceAndFailsClosed(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("nccl-rocm", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	df := string(b)

	for _, want := range []string{
		`grep -q "Redistribution and use in source and binary forms"`,
		`grep -q "Neither the name of"`,
		`cp "$found" /out/licenses/rccl-LICENSE.txt`,
	} {
		if !strings.Contains(df, want) {
			t.Errorf("nccl-rocm/Dockerfile no longer contains %q", want)
		}
	}
	if strings.Contains(df, "WARNING: could not locate RCCL") {
		t.Error("nccl-rocm/Dockerfile warns on a missing RCCL licence instead of failing the build")
	}

	// The copy into /licenses must be in the FINAL stage, after the last FROM.
	last := strings.LastIndex(df, "\nFROM ")
	if last < 0 {
		t.Fatal("nccl-rocm/Dockerfile has no FROM line")
	}
	if !strings.Contains(df[last:], "COPY --from=build /out/licenses/ /licenses/") {
		t.Error("nccl-rocm's final stage does not copy the RCCL licence into /licenses")
	}
}
