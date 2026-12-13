// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// clockprobe-rocm on the host harness (hostharness_test.go), against a
// simulated amdgpu sysfs tree (hostharness_amdsysfs_test.go). Its FMA load
// never runs here; what it samples is whatever the fixture says. A readable
// fixture holds the clock at 24% of its ladder top under full busy and a cool
// temperature, so a run that reaches its judgement Fails on the clock floor:
// no case can Pass.
func init() {
	measurands := []string{"sustained_clock_pct", "min_sm_clock_pct", "gpu_temp_c", "mem_clock_pct",
		"power_limit_ratio_pct", "sm_clock_mhz", "max_sm_clock_pct", "mem_clock_mhz", "mean_temp_under_load_c",
		"power_draw_w", "gpu_utilization_pct", "sustained_fma_throughput_tflops"}
	healthy := healthyAMD()
	noHwmon := healthyAMD()
	noHwmon.noHwmon = true
	cutLadder := healthyAMD()
	cutLadder.sclk = sclkCutOff
	cutMclk := healthyAMD()
	cutMclk.mclk = "0: 900Mhz\n1: 13"
	badTemp := healthyAMD()
	badTemp.temp = "\n"
	rasUnreadable := healthyAMD()
	rasUnreadable.ras = map[string]string{"umc": "Query currently inaccessible\n"}
	gfxDisplay := healthyAMD()
	gfxDisplay.noCards = true

	// A probe shorter than 10s is raised to 10s; every case that reaches the
	// window spends it.
	base := map[string]string{"BURNIN_DURATION_SECONDS": "10", "CLOCKPROBE_SAMPLE_INTERVAL_MS": "100",
		"BURNIN_PROC_ROOT": "{dir}/absent-proc"}
	env := func(extra map[string]string) map[string]string {
		out := withAMDEnv(base)
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	registerHostRunner(hostRunner{
		dir: "clockprobe-rocm", kind: "clockprobe", sources: []string{"clockprobe_rocm.cc"}, hip: true,
		defines: []string{`BURNIN_BUILT_TARGETS="gfx942"`},
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env: env(map[string]string{"FAKE_NVML_BUSES": ""}), setup: healthy.setup,
				want: onlyError, marker: `^CLOCKPROBE_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:   env(map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv}),
				setup: healthy.setup,
				want:  []runner.Verdict{runner.VerdictSkip}, marker: `^CLOCKPROBE_SKIP: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env: env(map[string]string{"BURNIN_RESOURCE_LIMITS": "amd.com/gpu=2"}), setup: healthy.setup,
				want: errorOrFail, marker: `^CLOCKPROBE_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no HSA runtime on the node",
				env: env(map[string]string{"CUDASHIM_DRIVER": "missing"}), setup: healthy.setup,
				want: onlyError, marker: `^CLOCKPROBE_ERROR: hipGetDeviceCount`,
			},
			{
				id: caseTelemetryMissing, name: "no amdgpu card in sysfs for the device",
				env: env(nil), setup: gfxDisplay.setup,
				want: onlyError, marker: `^CLOCKPROBE_ERROR: .*no sysfs card matched`,
			},
			{
				id: caseTelemetryMissing, name: "a card with no hwmon directory",
				env: env(nil), setup: noHwmon.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: `^CLOCKPROBE_FAIL: .*sustained clock`,
				absent: []string{"gpu_temp_c", "mean_temp_under_load_c", "power_draw_w", "power_limit_ratio_pct"},
			},
			{
				id: caseCounterUnreadable, name: "the temperature sensor answers nothing",
				env: env(nil), setup: badTemp.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: `^CLOCKPROBE_FAIL: `,
				absent: []string{"gpu_temp_c", "mean_temp_under_load_c"},
			},
			{
				id: caseCounterUnreadable, name: "the UMC RAS block is inaccessible",
				env: env(nil), setup: rasUnreadable.setup,
				want: []runner.Verdict{runner.VerdictFail}, marker: `^CLOCKPROBE_FAIL: `,
				absent: amdRASUMCKeys,
			},
			{
				id: caseCounterUnreadable, name: "pp_dpm_sclk becomes unreadable mid-window",
				env: env(nil), setup: healthy.setup,
				during: rewriteAfter(500*time.Millisecond, "pp_dpm_sclk", "garbage\n"),
				want:   onlyError, marker: `^CLOCKPROBE_ERROR: .*no post-warmup clock sample`,
			},
			{
				id: caseTruncatedOutput, name: "pp_dpm_sclk cut off mid-level",
				env: env(nil), setup: cutLadder.setup,
				want: onlyError, marker: `^CLOCKPROBE_ERROR: .*pp_dpm_sclk unreadable`,
			},
			{
				id: caseTruncatedOutput, name: "pp_dpm_mclk cut off mid-level",
				env: env(nil), setup: cutMclk.setup,
				want: onlyError, marker: `^CLOCKPROBE_ERROR: .*pp_dpm_mclk`,
			},
			{
				id: caseFaultMidWindow, name: "the load kernel faults mid-window",
				env:   env(map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "6"}),
				setup: healthy.setup,
				want:  onlyError, marker: `^CLOCKPROBE_ERROR: .*(mid-run|synchronize|calibration)`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrectable RAS error during the window",
				env: env(map[string]string{"CLOCKPROBE_MIN_SUSTAINED_CLOCK_PCT": "1",
					"CLOCKPROBE_MIN_THERMAL_CLOCK_PCT": "1"}),
				setup:  healthy.setup,
				during: rasRiseAfter(1 * time.Second),
				want:   []runner.Verdict{runner.VerdictFail}, marker: `^CLOCKPROBE_FAIL: uncorrectable`,
				positive: []string{"amd_ras_umc_ue_window"},
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the load runs",
				env: env(map[string]string{"BURNIN_DURATION_SECONDS": "60"}), setup: healthy.setup,
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
			{
				id: caseTimeout, name: "the load kernel never completes",
				env: env(map[string]string{"CUDASHIM_HANG": "1"}), setup: healthy.setup,
				deadline: 8 * time.Second,
				want:     onlyError,
			},
		},
	}, measurands...)
}
