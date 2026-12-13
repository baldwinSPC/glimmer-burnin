// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

// The FP4 smoke runners on the host harness (hostharness_test.go), built from
// their real sources against the CUTLASS stand-in (hostharness_cutlass_test.go):
// the device plan, the three arch gates, the NVML window and the verdict are
// the shipped code; the block-scaled GEMM runs nothing and its host reference
// is empty, so no case can reach a Pass.

var fp4SmokeMeasurands = []string{"nonfinite_count", "max_abs_error", "max_rel_error", "max_abs_ref", "elapsed_ms",
	"tflops"}

func init() {
	registerHostRunner(hostRunner{
		dir: "compute-smoke", kind: "compute-smoke", sources: []string{"fp4_smoke.cu"},
		defines:   []string{`BURNIN_CUDA_ARCH="sm_120a"`},
		shimExtra: cutlassShimExtra, extraFiles: cutlassStandInHeaders,
		env:   map[string]string{"CUDASHIM_CC": "12.0"},
		cases: append(gemmHostCases("FP4_GEMM"), archHostCases("10.0", "12.1")...),
	}, fp4SmokeMeasurands...)
	registerHostRunner(hostRunner{
		dir: "compute-smoke-sm10x", kind: "compute-smoke", sources: []string{"fp4_smoke.cu"},
		defines:   []string{`BURNIN_CUDA_ARCH="sm_100a"`},
		shimExtra: cutlassShimExtra, extraFiles: cutlassStandInHeaders,
		env:   map[string]string{"CUDASHIM_CC": "10.0"},
		cases: append(gemmHostCases("FP4_GEMM"), archHostCases("12.0", "10.3")...),
	}, fp4SmokeMeasurands...)
}
