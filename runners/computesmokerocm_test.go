// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestComputeSmokeRocmBuildsItsCdnaPath keeps the compute-smoke-rocm image
// consistent with the kernels in its source.
//
// HIP has no JIT, so a CDNA part is measurable only if its target is in the
// offload list; and the build context is the runner directory, so a header the
// source includes is missing from the image unless the Dockerfile COPYs it. Both
// failures surface only as a failed image build or, worse, a node reported as
// unjudged, so they are held here.
func TestComputeSmokeRocmBuildsItsCdnaPath(t *testing.T) {
	raw, err := os.ReadFile("compute-smoke-rocm/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	df := string(raw)

	m := regexp.MustCompile(`(?m)^ARG GPU_TARGETS="([^"]*)"`).FindStringSubmatch(df)
	if m == nil {
		t.Fatal("compute-smoke-rocm/Dockerfile has no GPU_TARGETS default")
	}
	targets := strings.Fields(m[1])
	has := func(want string) bool {
		for _, t := range targets {
			if t == want {
				return true
			}
		}
		return false
	}
	if !has("gfx942") {
		t.Errorf("GPU_TARGETS %q has no gfx942: the MFMA kernels would be built for no part", m[1])
	}
	if !has("gfx1151") || !has("gfx1100") {
		t.Errorf("GPU_TARGETS %q dropped a gfx11 target; the WMMA path must keep gfx1151 and gfx1100", m[1])
	}

	src, err := os.ReadFile("compute-smoke-rocm/compute_smoke_rocm.cc")
	if err != nil {
		t.Fatal(err)
	}
	copyLine := regexp.MustCompile(`(?m)^COPY .*$`).FindString(df)
	for _, inc := range regexp.MustCompile(`(?m)^#include "([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		if !strings.Contains(copyLine, inc[1]) {
			t.Errorf("compute_smoke_rocm.cc includes %q but the Dockerfile COPY line does not carry it", inc[1])
		}
	}

	// The build must prove each target's device code holds its matrix
	// instruction, so a guard that stopped matching cannot ship an image whose
	// kernel body was compiled out.
	for _, instr := range []string{"v_wmma_f32_16x16x16_", "v_mfma_f32_16x16x16"} {
		if !strings.Contains(df, instr) {
			t.Errorf("Dockerfile does not assert %s in the device assembly", instr)
		}
	}
}
