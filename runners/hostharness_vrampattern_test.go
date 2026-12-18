// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// vram-pattern on the host harness (hostharness_test.go). Its verify kernel
// never runs here, so a round "reads back clean" by construction: every case
// injects a fault or cuts the run short, and none may Pass.
func init() {
	measurands := []string{"vram_miscompares", "vram_bit_flips", "vram_faulty_ranges", "vram_coverage_pct",
		"vram_tested_gb", "vram_pattern_rounds"}
	registerHostRunner(hostRunner{
		dir: "vram-pattern", kind: "vram-pattern", sources: []string{"vram_pattern.cu"},
		env: map[string]string{"BURNIN_VRAM_RETENTION_S": "0"},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": ""},
				want: onlyError, marker: `^VRAM_PATTERN_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
				want: []runner.Verdict{runner.VerdictSkip}, marker: `^VRAM_PATTERN_SKIP: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env:  map[string]string{"BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2"},
				want: errorOrFail, marker: `^VRAM_PATTERN_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no CUDA driver library on the node",
				env:  map[string]string{"CUDASHIM_DRIVER": "missing"},
				want: onlyError, marker: `^VRAM_PATTERN_ERROR: cudaGetDeviceCount`,
			},
			{
				// The kubelet's kill at the pod's deadline. The runner stops at
				// the next pass boundary and prints what it completed, marked
				// incomplete: an Error, so the rounds it reports are Partial,
				// never a verdict — but no longer an empty stdout.
				id: caseSIGTERM, name: "SIGTERM while the patterns run",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "60"},
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError, progress: true,
				marker: `^VRAM_PATTERN_ERROR: device 0: interrupted by SIGTERM after [1-9][0-9]* complete round\(s\); the result is incomplete`,
				check: func(res runner.Result) []string {
					if _, ok := res.Partial["vramPatternRounds"]; !ok {
						return []string{"no vram_pattern_rounds in the interrupted run's partial record"}
					}
					return nil
				},
			},
			{
				id: caseTimeout, name: "a pattern kernel that never completes",
				env:      map[string]string{"CUDASHIM_HANG": "1", "BURNIN_DURATION_SECONDS": "5"},
				deadline: 10 * time.Second,
				want:     onlyError,
			},
			{
				id: caseTruncatedOutput, name: "the read-back faults part-way through the window",
				env:  map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "3"},
				want: errorOrFail, marker: `^VRAM_PATTERN_(ERROR|FAIL): `,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable ECC error during a round",
				env:  map[string]string{"CUDASHIM_FAULT": "ecc", "CUDASHIM_FAULT_AFTER": "2"},
				want: []runner.Verdict{runner.VerdictFail}, marker: `^VRAM_PATTERN_FAIL: `,
			},
			{
				id: caseCounterUnreadable, name: "the ECC counters answer with an error",
				env: map[string]string{"FAKE_NVML_COUNTERS": "unknown", "CUDASHIM_FAULT": "ecc",
					"CUDASHIM_FAULT_AFTER": "2"},
				want: []runner.Verdict{runner.VerdictFail}, absent: memHealthKeys,
			},
			{
				id: caseTelemetryMissing, name: "no libnvidia-ml on the node",
				noNVML: true,
				env:    map[string]string{"CUDASHIM_FAULT": "ecc", "CUDASHIM_FAULT_AFTER": "2"},
				want:   []runner.Verdict{runner.VerdictFail}, absent: memHealthKeys,
			},
		},
	}, measurands...)
}
