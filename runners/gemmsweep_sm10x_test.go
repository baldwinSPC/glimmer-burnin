// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"regexp"
	"strings"
	"testing"
)

// gemm-sweep and gemm-sweep-sm10x are two images of ONE kind built from ONE
// source: the SM10x image compiles gemm_sweep.cu with BURNIN_GEMM_KERNEL_FAMILY=10,
// which turns its fp4 and fp8 cells into arch::Sm100 (tcgen05) kernels instead
// of arch::Sm120 ones (issue #651). Every way the two can be crossed builds an
// image that passes unit tests and then reports a datacentre fleet unjudged, or
// launches a kernel on a part that cannot run it, and none of that can be seen
// without a GPU — so the wiring is pinned here from the sources.

// The two copies are the same file. A .cu is not swept by
// TestSharedRunnerSourcesDoNotDrift (it reads .go and .h), so this is the guard.
func TestGemmSweepSourcesAreIdentical(t *testing.T) {
	sm12 := readRunnerFile(t, "gemm-sweep", "gemm_sweep.cu")
	sm10 := readRunnerFile(t, "gemm-sweep-sm10x", "gemm_sweep.cu")
	if sm12 != sm10 {
		t.Error("runners/gemm-sweep-sm10x/gemm_sweep.cu differs from runners/gemm-sweep/gemm_sweep.cu. " +
			"They are one source built two ways (BURNIN_GEMM_KERNEL_FAMILY); copy the edited file over " +
			"the other rather than letting one image's fix miss the other")
	}
}

func TestGemmSweepKernelFamiliesDoNotCross(t *testing.T) {
	src := readRunnerFile(t, "gemm-sweep", "gemm_sweep.cu")
	for _, want := range []string{
		"#define BURNIN_GEMM_KERNEL_FAMILY 12",
		"using ArchTag          = cutlass::arch::Sm100;",
		"using ArchTag          = cutlass::arch::Sm120;",
		"defined(CUTLASS_ARCH_MMA_SM100_SUPPORTED)",
		"defined(CUTLASS_ARCH_MMA_SM120_SUPPORTED)",
		"using ArchTag      = tcfamily::ArchTag;",
		"burnin::kernelFamilyCovers(p, BURNIN_GEMM_KERNEL_FAMILY, cc_int)",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("gemm_sweep.cu no longer contains %q; the per-family kernel switch and the gate that "+
				"refuses the other family must move together", want)
		}
	}
	// The family gate must come before the cubin gate, or a B200 on the SM12x
	// image is told to rebuild with an sm_100 CUDA_ARCH — compiling the Sm120
	// kernel for it (issue #10's loop).
	fam := strings.Index(src, "burnin::kernelFamilyCovers(")
	arch := strings.Index(src, "burnin::archCovers(kBuiltArch")
	if fam < 0 || arch < 0 || fam > arch {
		t.Error("gemm_sweep.cu must ask kernelFamilyCovers before archCovers")
	}
}

func TestGemmSweepDockerfilesBuildTheirOwnFamily(t *testing.T) {
	sm12 := readRunnerFile(t, "gemm-sweep", "Dockerfile")
	sm10 := readRunnerFile(t, "gemm-sweep-sm10x", "Dockerfile")
	src := readRunnerFile(t, "gemm-sweep", "gemm_sweep.cu")

	if strings.Contains(sm12, "BURNIN_GEMM_KERNEL_FAMILY") {
		t.Error("runners/gemm-sweep must build the default (SM12x) family and name no other")
	}
	if !strings.Contains(sm12, "sm_10*)") {
		t.Error("runners/gemm-sweep/Dockerfile must refuse an SM10x CUDA_ARCH: it would compile the " +
			"Sm120 kernels for a part that cannot run them")
	}
	if strings.Count(sm10, `-DBURNIN_CUDA_ARCH="\"${arch}\"" -DBURNIN_GEMM_KERNEL_FAMILY=10`) != 2 {
		t.Error("both nvcc invocations in runners/gemm-sweep-sm10x/Dockerfile (the release build and the " +
			"#else coverage build) must pass -DBURNIN_GEMM_KERNEL_FAMILY=10")
	}
	if !strings.Contains(sm10, `if [ -z "${arch}" ]; then arch=sm_100f; fi`) {
		t.Error("the SM10x default CUDA_ARCH must be sm_100f, which covers CC 10.0 and 10.3 in one cubin")
	}
	if !emptyArchArgPattern.MatchString(sm10) {
		t.Error("gemm-sweep-sm10x must declare `ARG CUDA_ARCH=` empty and resolve it in the build")
	}
	if !strings.Contains(sm10, "sm_100a|sm_100f|sm_103a|sm_103f) ;;") {
		t.Error("runners/gemm-sweep-sm10x/Dockerfile must refuse any CUDA_ARCH that is not an SM10x target")
	}
	if !strings.Contains(sm10, "-DBURNIN_GEMM_ASSUME_NO_SM100_MMA") || strings.Contains(sm10, "ASSUME_NO_SM120_MMA") {
		t.Error("the SM10x #else coverage build must force the SM100 switch, not the SM120 one")
	}
	if !strings.Contains(sm10, "cuobjdump --list-elf") {
		t.Error("the SM10x Dockerfile must read the finished binary's ELF and refuse one with no SM10x cubin")
	}

	// Each GUARD_MARK must be a string the source prints in that family's #else,
	// or the "shipped binary took the #if side" check passes on any binary.
	mark := regexp.MustCompile(`ARG GUARD_MARK="([^"]+)"`)
	for dir, df := range map[string]string{"gemm-sweep": sm12, "gemm-sweep-sm10x": sm10} {
		m := mark.FindStringSubmatch(df)
		if m == nil || !strings.Contains(src, m[1]) {
			t.Errorf("%s GUARD_MARK %v is not a string gemm_sweep.cu prints", dir, m)
		}
	}
	if mark.FindStringSubmatch(sm12)[1] == mark.FindStringSubmatch(sm10)[1] {
		t.Error("the two images' GUARD_MARKs must differ: each must name its own family's #else")
	}
}

// No pin: a pin is a hardware-verification claim, and this image has never run
// on a B200 or a B300/GB300.
func TestGemmSweepSM10xIsNotPinned(t *testing.T) {
	images := readRunnerFile(t, "..", "pkg", "runnerimages", "images.go")
	if strings.Contains(images, "gemm-sweep-sm10x") && !strings.Contains(images, "UNVERIFIED") {
		t.Error("gemm-sweep-sm10x appears in pkg/runnerimages/images.go; pin it only after every cell " +
			"has passed on a B200 AND a B300/GB300")
	}
}
