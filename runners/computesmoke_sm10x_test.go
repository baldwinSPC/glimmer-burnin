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

// compute-smoke and compute-smoke-sm10x are two images of ONE kind whose kernels
// are different CUTLASS templates (arch::Sm120 vs arch::Sm100), and every way
// they can be crossed produces an image that builds, passes unit tests and then
// reports a datacenter fleet unjudged — or worse, launches a kernel on a part
// that cannot run it. None of that can be seen without a GPU, so the cross-wiring
// is pinned here from the sources (issue #10).

func readRunnerFile(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatalf("reading %s: %v", filepath.Join(parts...), err)
	}
	return string(b)
}

var kernelFamilyPattern = regexp.MustCompile(`constexpr int kKernelFamilyMajor = (\d+);`)

func TestComputeSmokeKernelFamiliesDoNotCross(t *testing.T) {
	for dir, want := range map[string]string{"compute-smoke": "12", "compute-smoke-sm10x": "10"} {
		m := kernelFamilyPattern.FindStringSubmatch(readRunnerFile(t, dir, "arch_match.h"))
		if m == nil || m[1] != want {
			t.Errorf("%s/arch_match.h kKernelFamilyMajor = %v, want %s: the kernel gate must name the "+
				"family the SAME directory's fp4_smoke.cu compiles, or it launches a kernel on a part "+
				"that cannot run it", dir, m, want)
		}
	}

	sm12 := readRunnerFile(t, "compute-smoke", "fp4_smoke.cu")
	sm10 := readRunnerFile(t, "compute-smoke-sm10x", "fp4_smoke.cu")
	if !strings.Contains(sm12, "using ArchTag      = cutlass::arch::Sm120;") {
		t.Error("compute-smoke/fp4_smoke.cu no longer compiles the Sm120 kernel; its kernel family " +
			"constant and this guard must move together")
	}
	if !strings.Contains(sm10, "using ArchTag      = cutlass::arch::Sm100;") ||
		strings.Contains(sm10, "cutlass::arch::Sm120") && !strings.Contains(sm10, "emits an Sm120 kernel") {
		t.Error("compute-smoke-sm10x/fp4_smoke.cu must compile cutlass::arch::Sm100 and nothing else")
	}
	if !strings.Contains(sm10, "defined(CUTLASS_ARCH_MMA_SM100_SUPPORTED)") ||
		strings.Contains(sm10, "defined(CUTLASS_ARCH_MMA_SM120_SUPPORTED)") {
		t.Error("compute-smoke-sm10x's block-scaled-MMA guard must key on the SM100 macro, not SM120/121: " +
			"a guard for the wrong family compiles the kernel out (or in) for the wrong toolkits")
	}
}

func TestComputeSmokeSM10xDockerfile(t *testing.T) {
	df := readRunnerFile(t, "compute-smoke-sm10x", "Dockerfile")
	src := readRunnerFile(t, "compute-smoke-sm10x", "fp4_smoke.cu")

	// The default has to be the family target: an `a` target covers one minor
	// and a B300 would load a B200's cubin and fail inside the kernel.
	if !strings.Contains(df, "if [ -z \"${arch}\" ]; then arch=sm_100f; fi") {
		t.Error("the SM10x default CUDA_ARCH must be sm_100f, which covers CC 10.0 and 10.3 in one cubin")
	}
	// An empty ARG, because publish-runner.yml passes CUDA_ARCH="" for `default`
	// and an ARG default would be overridden by it.
	if !emptyArchArgPattern.MatchString(df) {
		t.Error("compute-smoke-sm10x must declare `ARG CUDA_ARCH=` empty and resolve it in the build")
	}
	// The shared cuda_arch choice list offers sm_121a/sm_120a; this image must
	// refuse them rather than compile an Sm100 kernel for a part that cannot run it.
	if !strings.Contains(df, "sm_100a|sm_100f|sm_103a|sm_103f) ;;") {
		t.Error("the Dockerfile must refuse any CUDA_ARCH that is not an SM10x target")
	}
	for _, bad := range []string{"arch=sm_121a", "arch=sm_120a", "-arch=sm_90"} {
		if strings.Contains(df, bad) {
			t.Errorf("compute-smoke-sm10x/Dockerfile mentions %q as a build target", bad)
		}
	}

	// The #else guard string the Dockerfile greps for must be the one the source
	// actually prints, or the "shipped binary took the #if side" check is vacuous.
	m := regexp.MustCompile(`ARG GUARD_MARK="([^"]+)"`).FindStringSubmatch(df)
	if m == nil || !strings.Contains(src, m[1]) {
		t.Errorf("GUARD_MARK %v is not a string fp4_smoke.cu prints; the Dockerfile's guard would "+
			"pass on any binary", m)
	}
	if !strings.Contains(df, "cuobjdump --list-elf") {
		t.Error("the Dockerfile must read the finished binary's ELF and refuse a build with no SM10x cubin")
	}
}

// No pin: a pin is a hardware-verification claim, and this image has never run
// on a B200 or a B300/GB300.
func TestComputeSmokeSM10xIsNotPinned(t *testing.T) {
	images := readRunnerFile(t, "..", "pkg", "runnerimages", "images.go")
	if strings.Contains(images, "compute-smoke-sm10x") && !strings.Contains(images, "UNVERIFIED") {
		t.Error("compute-smoke-sm10x appears in pkg/runnerimages/images.go; pin it only after it has " +
			"passed on a B200 AND a B300/GB300")
	}
}
