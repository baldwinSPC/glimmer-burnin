// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import "github.com/baldwinSPC/glimmer-burnin/pkg/runner"

// gemm-sweep on the host harness (hostharness_test.go), built from its real
// sources against the CUTLASS stand-in (hostharness_cutlass_test.go). The bf16
// cell is the default: a CUTLASS 2.x GEMM whose host reference is the runner's
// own. The stand-in fills no operands, so that reference is all zeros and a
// window that completes has no yardstick (Error); no case can reach a Pass.
func init() {
	registerHostRunner(hostRunner{
		dir: "gemm-sweep", kind: "gemm-sweep", sources: []string{"gemm_sweep.cu"},
		defines:   []string{`BURNIN_CUDA_ARCH="sm_120a"`},
		shimExtra: cutlassShimExtra, extraFiles: cutlassStandInHeaders,
		env:   map[string]string{"CUDASHIM_CC": "12.0", "BURNIN_VARIANT_PRECISION": "bf16"},
		cases: append(gemmSweepHostCases(), gemmFamilyHostCases("10.0", "gemm-sweep-sm10x", "Sm120")...),
	}, gemmSweepMeasurands...)
	// The same source with its fp4/fp8 cells compiled as Sm100 kernels (#651).
	// The stand-in defines the SM100 macro, so the #if side compiles here too.
	registerHostRunner(hostRunner{
		dir: "gemm-sweep-sm10x", kind: "gemm-sweep", sources: []string{"gemm_sweep.cu"},
		defines:   []string{`BURNIN_CUDA_ARCH="sm_100f"`, "BURNIN_GEMM_KERNEL_FAMILY=10"},
		shimExtra: cutlassShimExtra, extraFiles: cutlassStandInHeaders,
		env:   map[string]string{"CUDASHIM_CC": "10.3", "BURNIN_VARIANT_PRECISION": "bf16"},
		cases: append(gemmSweepHostCases(), gemmFamilyHostCases("12.1", "gemm-sweep", "Sm100")...),
	}, gemmSweepMeasurands...)
}

var gemmSweepMeasurands = []string{"nonfinite_count", "max_abs_error", "max_relative_error", "max_abs_ref",
	"achieved_tflops", "wall_tflops", "kernel_duty_pct", "total_kernel_ms", "gemm_iterations", "samples_taken",
	"throttled_samples", "throttle_events", "power_cap_samples", "sm_clock_mhz", "gpu_temp_c", "power_draw_w",
	"enforced_power_limit_w", "gemmThroughputSpreadPct"}

// gemmFamilyHostCases are the two ways a part of the OTHER kernel family is
// refused: fp4/fp8 by the family gate, naming the covering image and no
// CUDA_ARCH; bf16 by the cubin gate, also naming the covering image.
func gemmFamilyHostCases(otherCC, otherImage, ownKernel string) []hostCase {
	return []hostCase{
		{
			id: caseUnusableRequest, name: "fp8 on the other kernel family (CC " + otherCC + ")",
			env:  map[string]string{"BURNIN_VARIANT_PRECISION": "fp8", "CUDASHIM_CC": otherCC},
			want: onlyError, marker: `^GEMM_SWEEP_ERROR: .*kernel is cutlass::arch::` + ownKernel + `.*run the ` + otherImage + ` image`,
		},
		{
			id: caseUnusableRequest, name: "bf16 on the other family's part (CC " + otherCC + ")",
			env:  map[string]string{"CUDASHIM_CC": otherCC},
			want: onlyError, marker: `^GEMM_SWEEP_ERROR: .*that is the ` + otherImage + ` image`,
		},
	}
}

func gemmSweepHostCases() []hostCase {
	cases := gemmHostCases("GEMM_SWEEP")
	cases = append(cases,
		hostCase{
			id: caseUnusableRequest, name: "no precision named",
			env:  map[string]string{"BURNIN_VARIANT_PRECISION": unsetEnv},
			want: onlyError, marker: `^GEMM_SWEEP_ERROR: BURNIN_VARIANT_PRECISION is not set`,
		},
		hostCase{
			id: caseNoDevice, name: "fp4 on a part without it (CC 9.0)",
			env:  map[string]string{"BURNIN_VARIANT_PRECISION": "fp4", "CUDASHIM_CC": "9.0"},
			want: []runner.Verdict{runner.VerdictSkip}, marker: `^GEMM_SWEEP_SKIP: `,
		},
		hostCase{
			id: caseUnusableRequest, name: "an image built for another arch (CC 9.0, bf16)",
			env:  map[string]string{"CUDASHIM_CC": "9.0"},
			want: onlyError, marker: `^GEMM_SWEEP_ERROR: `,
		},
		hostCase{
			id: caseFaultMidWindow, name: "the fp4 cell: an uncorrectable ECC error from the device",
			env: map[string]string{"BURNIN_VARIANT_PRECISION": "fp4", "CUDASHIM_FAULT": "ecc",
				"CUDASHIM_FAULT_AFTER": "3"},
			want: onlyError, marker: `^GEMM_SWEEP_ERROR: .*uncorrectable ECC`,
		},
		hostCase{
			id: caseFaultMidWindow, name: "the fp8 cell: an illegal address mid-window",
			env: map[string]string{"BURNIN_VARIANT_PRECISION": "fp8", "CUDASHIM_FAULT": "illegal-address",
				"CUDASHIM_FAULT_AFTER": "3"},
			want: onlyError, marker: `^GEMM_SWEEP_ERROR: .*illegal memory access`,
		},
		hostCase{
			id: caseCounterUnreadable, name: "temperature, power and clock reasons answer with an error",
			env:  map[string]string{"FAKE_NVML_TELEMETRY": "unknown", "FAKE_NVML_THROTTLE": "unknown"},
			want: onlyError, absent: []string{"gpu_temp_c", "power_draw_w", "throttle_reasons_mask"},
		},
	)
	return cases
}
