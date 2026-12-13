// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// vram-pattern-rocm on the host harness (hostharness_test.go). Its verify
// kernel never runs here, so a round "reads back clean" by construction: every
// case injects a fault or cuts the run short. The two faults that only the
// window's bracketing reads can see — a RAS uncorrectable count that rises and
// a fatal amdgpu kernel-log line on the device under test — are injected into
// an otherwise clean run, so it is their gate alone that keeps it from Passing.

// amdgpuRingTimeout is a fatal amdgpu kernel-log record naming the device
// under test (kmsg/kernsig_table.h's ring_timeout row).
const amdgpuRingTimeout = "amdgpu " + soakBus + ": amdgpu: ring gfx_0.0.0 timeout, signaled seq=1, emitted seq=2"

// kmsgAppendAfter appends one kernel-log record to {dir}/kmsg d into the run.
func kmsgAppendAfter(d time.Duration, line string) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, _ *os.Process) {
		time.Sleep(d)
		appendLine(filepath.Join(c.dir, "kmsg"), "3,1,1000,-;"+line)
	}
}

func init() {
	measurands := []string{"vram_miscompares", "vram_bit_flips", "vram_faulty_ranges", "vram_coverage_pct",
		"vram_tested_gb", "vram_pattern_rounds"}
	healthy := healthyAMD()
	rasUnreadable := healthyAMD()
	rasUnreadable.ras = map[string]string{"umc": "Query currently inaccessible\n"}
	ecc := map[string]string{"CUDASHIM_FAULT": "ecc", "CUDASHIM_FAULT_AFTER": "2"}
	env := func(extra map[string]string) map[string]string {
		out := withAMDEnv(map[string]string{"HIPSHIM_GFX": "gfx1151", "BURNIN_VRAM_RETENTION_S": "0"})
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	with := func(a, b map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range a {
			out[k] = v
		}
		for k, v := range b {
			out[k] = v
		}
		return out
	}
	registerHostRunner(hostRunner{
		dir: "vram-pattern-rocm", kind: "vram-pattern", sources: []string{"vram_pattern_rocm.cc"}, hip: true,
		defines: []string{`BURNIN_BUILT_TARGETS="gfx1151"`},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env: env(map[string]string{"FAKE_NVML_BUSES": ""}), setup: healthy.setup,
				want: onlyError, marker: `^VRAM_PATTERN_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:   env(map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv}),
				setup: healthy.setup,
				want:  []runner.Verdict{runner.VerdictSkip}, marker: `^VRAM_PATTERN_SKIP: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env: env(map[string]string{"BURNIN_RESOURCE_LIMITS": "amd.com/gpu=2"}), setup: healthy.setup,
				want: errorOrFail, marker: `^VRAM_PATTERN_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no HSA runtime on the node",
				env: env(map[string]string{"CUDASHIM_DRIVER": "missing"}), setup: healthy.setup,
				want: onlyError, marker: `^VRAM_PATTERN_ERROR: hipGetDeviceCount`,
			},
			{
				id: caseTelemetryMissing, name: "no amdgpu sysfs at all",
				env:  env(with(ecc, map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/absent-sys"})),
				want: []runner.Verdict{runner.VerdictFail}, marker: `^VRAM_PATTERN_FAIL: `,
				absent: append(append([]string{}, amdRASUMCKeys...), "amd_bad_pages_window"),
			},
			{
				id: caseTelemetryMissing, name: "no kernel log to watch",
				env:   env(with(ecc, map[string]string{"BURNIN_KMSG_PATH": "{dir}/absent-kmsg"})),
				setup: healthy.setup,
				want:  []runner.Verdict{runner.VerdictFail}, marker: `^VRAM_PATTERN_FAIL: `,
				absent: []string{"xid_count", "xid_fatal_count"},
			},
			{
				id: caseCounterUnreadable, name: "the UMC RAS block is inaccessible",
				env: env(ecc), setup: rasUnreadable.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: `^VRAM_PATTERN_FAIL: `,
				absent: amdRASUMCKeys,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable ECC error during a round",
				env: env(ecc), setup: healthy.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: `^VRAM_PATTERN_FAIL: .*uncorrectable ECC`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable RAS error during the window",
				env: env(map[string]string{"BURNIN_DURATION_SECONDS": "4"}), setup: healthy.setup,
				during: rasRiseAfter(1 * time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, marker: `^VRAM_PATTERN_FAIL: uncorrectable`,
				positive: []string{"amd_ras_umc_ue_window"},
			},
			{
				id: caseFaultMidWindow, name: "a fatal amdgpu kernel-log line on the device under test",
				env: env(map[string]string{"BURNIN_DURATION_SECONDS": "4"}), setup: healthy.setup,
				during: kmsgAppendAfter(1*time.Second, amdgpuRingTimeout),
				want:   []runner.Verdict{runner.VerdictFail}, marker: `^VRAM_PATTERN_FAIL: .*fatal kernel-log`,
				positive: []string{"xid_fatal_count"},
			},
			{
				id: caseTruncatedOutput, name: "the read-back faults part-way through the window",
				env:   env(map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "3"}),
				setup: healthy.setup,
				want:  errorOrFail, marker: `^VRAM_PATTERN_(ERROR|FAIL): `,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the patterns run",
				env: env(map[string]string{"BURNIN_DURATION_SECONDS": "60"}), setup: healthy.setup,
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
			{
				id: caseTimeout, name: "a pattern kernel that never completes",
				env: env(map[string]string{"CUDASHIM_HANG": "1", "BURNIN_DURATION_SECONDS": "5"}), setup: healthy.setup,
				deadline: 10 * time.Second,
				want:     onlyError,
			},
		},
	}, measurands...)
}
