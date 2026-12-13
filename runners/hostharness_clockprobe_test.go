// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// clockprobe on the host harness (hostharness_test.go). Its FMA load never
// runs here, and the stand-in driver answers a fixed SM clock, so every case
// injects a fault — a fatal Xid where the fault under test is one clockprobe
// deliberately leaves to a gate — or cuts the run short. None may Pass.
//
// clockprobe opens NVML itself for its measurement (nvml_dynamic.h), so a
// missing or refusing driver is its own Error, not mem_health.h's omission.
func init() {
	measurands := []string{"sustained_clock_pct", "min_sm_clock_pct", "gpu_temp_c", "throttled_samples",
		"throttle_events", "mem_clock_pct", "sm_clock_mhz", "max_sm_clock_pct", "mem_clock_mhz",
		"mean_temp_under_load_c", "temp_at_min_clock_c", "power_draw_w", "mean_power_w",
		"gpu_utilization_pct", "mem_utilization_pct", "sustained_fma_throughput_tflops",
		"peak_fma_throughput_tflops", "throughput_consistency_pct"}
	xid := map[string]string{"FAKE_NVML_XID_KMSG": "{dir}/kmsg", "FAKE_NVML_XID_LINE": fatalXidLine,
		"FAKE_NVML_XID_AFTER": "3"}
	fail := []runner.Verdict{runner.VerdictFail}
	registerHostRunner(hostRunner{
		dir: "clockprobe", kind: "clockprobe", sources: []string{"clockprobe.cu"},
		env:       map[string]string{"CLOCKPROBE_SAMPLE_INTERVAL_MS": "100"},
		shimExtra: busyStreamShim,
		cases: []hostCase{
			{
				id: caseNoDevice, name: "no device with a GPU allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": ""},
				want: onlyError, marker: `^CLOCKPROBE_ERROR: `,
			},
			{
				id: caseNoDevice, name: "no device and none allocated",
				env:  map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
				want: []runner.Verdict{runner.VerdictSkip}, marker: `^CLOCKPROBE_SKIP: `,
			},
			{
				id: caseFewerDevices, name: "two GPUs allocated, one visible",
				env:  map[string]string{"BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2"},
				want: errorOrFail, marker: `^CLOCKPROBE_(ERROR|FAIL): `,
			},
			{
				id: caseToolNotFound, name: "no CUDA driver library on the node",
				env:  map[string]string{"CUDASHIM_DRIVER": "missing"},
				want: onlyError, marker: `^CLOCKPROBE_ERROR: cudaGetDeviceCount`,
			},
			{
				id: caseTelemetryMissing, name: "no libnvidia-ml with a device visible",
				noNVML: true,
				want:   onlyError, marker: `^CLOCKPROBE_ERROR: .*libnvidia-ml`,
			},
			{
				id: caseTelemetryMissing, name: "the driver refuses nvmlInit",
				env:  map[string]string{"FAKE_NVML_INIT": "driver-not-loaded"},
				want: onlyError, marker: `^CLOCKPROBE_ERROR: nvmlInit`,
			},
			{
				id: caseCounterUnreadable, name: "temperature, power and utilization answer with an error",
				env:  withEnv(xid, "FAKE_NVML_TELEMETRY", "unknown"),
				want: fail,
				absent: []string{"gpu_temp_c", "mean_temp_under_load_c", "temp_at_min_clock_c", "power_draw_w",
					"mean_power_w", "gpu_utilization_pct", "mem_utilization_pct"},
			},
			{
				id: caseCounterUnreadable, name: "the device fell off the bus for every telemetry read",
				env:  withEnv(withEnv(xid, "FAKE_NVML_TELEMETRY", "lost"), "FAKE_NVML_THROTTLE", "unknown"),
				want: fail,
				absent: []string{"gpu_temp_c", "power_draw_w", "gpu_utilization_pct", "throttled_samples",
					"throttle_events"},
			},
			{
				id: caseCounterUnreadable, name: "the clock-event reasons answer with an error",
				env:    withEnv(xid, "FAKE_NVML_THROTTLE", "unknown"),
				want:   fail,
				absent: []string{"throttled_samples", "throttle_events"},
			},
			{
				id: caseCounterUnreadable, name: "the ECC counters answer with an error",
				env:    withEnv(xid, "FAKE_NVML_COUNTERS", "unknown"),
				want:   fail,
				absent: memHealthKeys,
			},
			{
				id: caseFaultMidWindow, name: "a fatal Xid on the device under test",
				env:  xid,
				want: fail, marker: `^CLOCKPROBE_FAIL: .*fatal kernel-log event`,
			},
			{
				id: caseFaultMidWindow, name: "an uncorrected ECC error during the window",
				env:  map[string]string{"FAKE_NVML_UNCORRECTED_STEP": "1"},
				want: fail, marker: `^CLOCKPROBE_FAIL: .*uncorrected ECC`,
				positive: []string{"ecc_uncorrected", "ecc_errors"},
			},
			{
				id: caseFaultMidWindow, name: "an illegal address from the load",
				env:  map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "4"},
				want: errorOrFail, marker: `^CLOCKPROBE_(ERROR|FAIL): `,
			},
			{
				id: caseTruncatedOutput, name: "the device stops answering part-way through the window",
				env:  map[string]string{"CUDASHIM_FAULT": "launch-failure", "CUDASHIM_FAULT_AFTER": "8"},
				want: errorOrFail, marker: `^CLOCKPROBE_(ERROR|FAIL): `,
			},
			{
				id: caseSIGTERM, name: "SIGTERM while the load runs",
				env:    map[string]string{"BURNIN_DURATION_SECONDS": "60"},
				during: sigtermAfter(1500 * time.Millisecond),
				want:   onlyError,
			},
			{
				id: caseTimeout, name: "a load kernel that never completes",
				env:      map[string]string{"CUDASHIM_HANG": "1"},
				deadline: 10 * time.Second,
				want:     onlyError,
			},
		},
	}, measurands...)
}

// busyStreamShim makes a stream answer "not ready" for a few queries after
// each launch, as a stream running a kernel does. clockprobe samples NVML only
// while its load is in flight; against a stream that is always done it takes
// no sample and stops at its own "measured nothing" Error, before any of the
// reads a case injects a fault into. The answer comes from the stand-in
// runtime's own query, so a hang or a context fault still wins.
const busyStreamShim = `#pragma once
inline cudaError_t hostharnessBusyQuery(cudaStream_t) {
  if (cudaError_t e = cudashim::complete(false)) return e;
  static std::atomic<long> n{0};
  return (++n % 4) != 0 ? cudaErrorNotReady : cudaSuccess;
}
#define cudaStreamQuery hostharnessBusyQuery
`
