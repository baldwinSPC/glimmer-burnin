// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// gemm-sweep-rocm on the host harness (hostharness_test.go). Every kernel sets
// a `ran` flag the host reads before it compares anything. Here no kernel
// runs, so by default the flag stays 0 and the runner refuses the window as an
// Error. GEMMSHIM_KERNEL_RAN stages the other fault: a kernel that ran and
// wrote nothing, which leaves D as the zeros the runner cleared it to — the
// runner's "device output is all zeros" Fail. Neither can Pass, and the second
// keeps the window going long enough for the sysfs sampler's faults to show.
const gemmSweepROCmShim = `// gemm-sweep-rocm's kernels, as the host harness launches them.
#pragma once
#include <cstdlib>
// A launch of one of the GEMM kernels: it computes nothing. Under
// GEMMSHIM_KERNEL_RAN it reports that it ran — a device that executed the
// kernel and wrote no result.
inline void stubbedLaunch(const float *, const float *, float *, int, int, int *ran) {
  if (std::getenv("GEMMSHIM_KERNEL_RAN") != nullptr) *ran = 1;
}
inline void stubbedLaunch(const double *, const double *, double *, int, int, int *ran) {
  if (std::getenv("GEMMSHIM_KERNEL_RAN") != nullptr) *ran = 1;
}
`

func init() {
	measurands := []string{"nonfinite_count", "max_abs_error", "max_relative_error", "achieved_tflops",
		"total_kernel_ms", "gemm_iterations", "sm_clock_mhz", "gpu_temp_c", "power_draw_w"}
	healthy := healthyAMD()
	noHwmon := healthyAMD()
	noHwmon.noHwmon = true
	badTemp := healthyAMD()
	badTemp.temp = "\n"
	badSclk := healthyAMD()
	badSclk.sclk = "0: 500Mhz\n1: 1500Mhz\n2: 21"
	ran := func(extra map[string]string) map[string]string {
		out := map[string]string{"GEMMSHIM_KERNEL_RAN": "1"}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	env := func(extra map[string]string) map[string]string {
		out := withAMDEnv(map[string]string{"HIPSHIM_GFX": "gfx1151", "BURNIN_VARIANT_PRECISION": "bf16",
			"BURNIN_DURATION_SECONDS": "2"})
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	allZeros := `^GEMM_SWEEP_FAIL: .*all zeros`
	registerHostRunner(hostRunner{
		dir: "gemm-sweep-rocm", kind: "gemm-sweep", sources: []string{"gemm_sweep_rocm.cc"}, hip: true,
		defines:   []string{`BURNIN_BUILT_TARGETS="gfx1151"`},
		shimExtra: gemmSweepROCmShim,
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env: env(map[string]string{"FAKE_NVML_BUSES": ""}), setup: healthy.setup,
				want: onlyError, marker: `^GEMM_SWEEP_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:   env(map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv}),
				setup: healthy.setup,
				want:  []runner.Verdict{runner.VerdictSkip}, marker: `^GEMM_SWEEP_SKIP: `,
			},
			{
				id: caseNoDevice, name: "a part this build carries no code for",
				env: env(map[string]string{"HIPSHIM_GFX": "gfx942"}), setup: healthy.setup,
				want: onlyError, marker: `^GEMM_SWEEP_ERROR: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env: env(map[string]string{"BURNIN_RESOURCE_LIMITS": "amd.com/gpu=2"}), setup: healthy.setup,
				want: errorOrFail, marker: `^GEMM_SWEEP_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no HSA runtime on the node",
				env: env(map[string]string{"CUDASHIM_DRIVER": "missing"}), setup: healthy.setup,
				want: onlyError, marker: `^GEMM_SWEEP_ERROR: no usable HIP device`,
			},
			{
				id: caseUnusableRequest, name: "no precision named",
				env: env(map[string]string{"BURNIN_VARIANT_PRECISION": unsetEnv}), setup: healthy.setup,
				want: onlyError, marker: `^GEMM_SWEEP_ERROR: BURNIN_VARIANT_PRECISION is not set`,
			},
			{
				id: caseTelemetryMissing, name: "no amdgpu sysfs at all",
				env:  env(ran(map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/absent-sys"})),
				want: []runner.Verdict{runner.VerdictFail}, marker: allZeros,
				absent: []string{"sm_clock_mhz", "gpu_temp_c", "power_draw_w"},
			},
			{
				id: caseTelemetryMissing, name: "a card with no hwmon directory",
				env: env(ran(nil)), setup: noHwmon.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: allZeros,
				absent: []string{"gpu_temp_c", "power_draw_w"},
			},
			{
				id: caseCounterUnreadable, name: "the temperature sensor answers nothing",
				env: env(ran(nil)), setup: badTemp.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: allZeros,
				absent: []string{"gpu_temp_c"},
			},
			{
				id: caseCounterUnreadable, name: "pp_dpm_sclk names no active level",
				env: env(ran(nil)), setup: badSclk.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: allZeros,
				absent: []string{"sm_clock_mhz"},
			},
			{
				id: caseFaultMidWindow, name: "a kernel that runs and writes nothing",
				env: env(ran(nil)), setup: healthy.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: allZeros,
			},
			{
				id: caseFaultMidWindow, name: "a kernel with no body for the part",
				env: env(nil), setup: healthy.setup,
				want: onlyError, marker: `^GEMM_SWEEP_ERROR: .*wrote nothing`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable ECC error during the window",
				env:   env(ran(map[string]string{"CUDASHIM_FAULT": "ecc", "CUDASHIM_FAULT_AFTER": "7"})),
				setup: healthy.setup,
				want:  onlyError, marker: `^GEMM_SWEEP_ERROR: .*uncorrectable ECC`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable RAS error during the window",
				env: env(ran(map[string]string{"BURNIN_DURATION_SECONDS": "4"})), setup: healthy.setup,
				during: rasRiseAfter(1 * time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, positive: []string{"amd_ras_umc_ue_window"},
			},
			{
				id: caseTruncatedOutput, name: "the result read-back faults",
				env:   env(ran(map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "3"})),
				setup: healthy.setup,
				want:  onlyError, marker: `^GEMM_SWEEP_ERROR: .*hipMemcpy D`,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the window runs",
				env: env(ran(map[string]string{"BURNIN_DURATION_SECONDS": "60"})), setup: healthy.setup,
				during: sigtermAfter(3 * time.Second),
				want:   onlyError,
			},
			{
				id: caseTimeout, name: "the GEMM kernel never completes",
				env: env(map[string]string{"CUDASHIM_HANG": "1"}), setup: healthy.setup,
				deadline: 8 * time.Second,
				want:     onlyError,
			},
		},
	}, measurands...)
}
