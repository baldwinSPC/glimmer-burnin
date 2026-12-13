// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// compute-smoke-rocm on the host harness (hostharness_test.go). Its WMMA tile
// never runs here, so the output buffer keeps the sentinel the runner fills it
// with and every GEMM that completes reads as unwritten — a Fail by the
// runner's own check, never a Pass. The stand-in device is a gfx1151 (RDNA3.5,
// WMMA, wave32), and the build carries code for gfx1151 alone, so the gfx gate
// faults are each one HIPSHIM_GFX away.
func init() {
	measurands := []string{"nonfinite_count", "max_abs_error", "max_abs_ref", "elapsed_ms"}
	healthy := healthyAMD()
	rasUnreadable := healthyAMD()
	rasUnreadable.ras = map[string]string{"umc": "Query currently inaccessible\n"}
	env := func(extra map[string]string) map[string]string {
		out := withAMDEnv(map[string]string{"HIPSHIM_GFX": "gfx1151"})
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	registerHostRunner(hostRunner{
		dir: "compute-smoke-rocm", kind: "compute-smoke", sources: []string{"compute_smoke_rocm.cc"}, hip: true,
		defines: []string{`BURNIN_BUILT_TARGETS="gfx1151"`},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env: env(map[string]string{"FAKE_NVML_BUSES": ""}), setup: healthy.setup,
				want: onlyError, marker: `^WMMA_GEMM_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:   env(map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv}),
				setup: healthy.setup,
				want:  []runner.Verdict{runner.VerdictSkip}, marker: `^WMMA_GEMM_SKIP: `,
			},
			{
				id: caseNoDevice, name: "a part with no matrix cores",
				env: env(map[string]string{"HIPSHIM_GFX": "gfx1030"}), setup: healthy.setup,
				want: []runner.Verdict{runner.VerdictSkip}, marker: `^WMMA_GEMM_SKIP: .*no matrix cores`,
				absent: measurands,
			},
			{
				id: caseNoDevice, name: "a part this build carries no code for",
				env: env(map[string]string{"HIPSHIM_GFX": "gfx942"}), setup: healthy.setup,
				want: onlyError, marker: `^WMMA_GEMM_ERROR: .*gfx942`,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env: env(map[string]string{"BURNIN_RESOURCE_LIMITS": "amd.com/gpu=2"}), setup: healthy.setup,
				want: errorOrFail, marker: `^WMMA_GEMM_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no HSA runtime on the node",
				env: env(map[string]string{"CUDASHIM_DRIVER": "missing"}), setup: healthy.setup,
				want: onlyError, marker: `^WMMA_GEMM_ERROR: no usable HIP device`,
			},
			{
				id: caseTelemetryMissing, name: "no amdgpu sysfs at all",
				env:  env(map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/absent-sys"}),
				want: []runner.Verdict{runner.VerdictFail}, marker: `^WMMA_GEMM_FAIL: .*did not write`,
				absent: append(append([]string{}, amdRASUMCKeys...), "amd_bad_pages_window"),
			},
			{
				id: caseCounterUnreadable, name: "the UMC RAS block is inaccessible",
				env: env(nil), setup: rasUnreadable.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: `^WMMA_GEMM_FAIL: `,
				absent: amdRASUMCKeys,
			},
			{
				id: caseCounterUnreadable, name: "a gfx target that does not parse",
				env: env(map[string]string{"HIPSHIM_GFX": "unknown-target"}), setup: healthy.setup,
				want: onlyError, marker: `^WMMA_GEMM_ERROR: .*could not parse`,
			},
			{
				id: caseFaultMidWindow, name: "the tile kernel writes nothing",
				env: env(nil), setup: healthy.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: `^WMMA_GEMM_FAIL: .*sentinel`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable ECC error under the GEMM",
				env:   env(map[string]string{"CUDASHIM_FAULT": "ecc", "CUDASHIM_FAULT_AFTER": "1"}),
				setup: healthy.setup,
				want:  onlyError, marker: `^WMMA_GEMM_ERROR: .*uncorrectable ECC`,
			},
			{
				id: caseTruncatedOutput, name: "the result read-back faults",
				env:   env(map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "2"}),
				setup: healthy.setup,
				want:  onlyError, marker: `^WMMA_GEMM_ERROR: .*hipMemcpy D`,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the GEMM is in flight",
				env: env(map[string]string{"CUDASHIM_HANG": "1"}), setup: healthy.setup,
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
			{
				id: caseTimeout, name: "the tile kernel never completes",
				env: env(map[string]string{"CUDASHIM_HANG": "1"}), setup: healthy.setup,
				deadline: 6 * time.Second,
				want:     onlyError,
			},
		},
	}, measurands...)
}
