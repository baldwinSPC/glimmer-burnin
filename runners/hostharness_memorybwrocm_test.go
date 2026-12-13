// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// amdHostCases are the cases every -rocm device runner of this file's family
// answers on the host harness, against the amdgpu sysfs tree of
// hostharness_amdsysfs_test.go. prefix is the runner's marker prefix
// ("MEMORY_BW"); buses the devices the stand-in runtime shows. The copies and
// kernels here run against host memory with the host clock, so a run with no
// injected fault would "measure" this machine: every case below cuts the run
// short or injects a fault, and none may Pass.
func amdHostCases(prefix string, buses []string) []hostCase {
	bus := buses[0]
	sys := amdSysfsTree(buses...)
	allBuses := joinBuses(buses)
	gpus := "amd.com/gpu=" + string(rune('0'+len(buses)))
	errMarker := `^` + prefix + `_ERROR: `
	anyMarker := `^` + prefix + `_(ERROR|FAIL): `
	base := map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/sys", "FAKE_NVML_BUSES": allBuses,
		"BURNIN_RESOURCE_LIMITS": gpus}
	env := func(kv ...string) map[string]string {
		out := map[string]string{}
		for k, v := range base {
			out[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	// A context fault part-way: the stand-in runtime answers the injected
	// error from the third completion on.
	fault := []string{"CUDASHIM_FAULT", "illegal-address", "CUDASHIM_FAULT_AFTER", "3"}
	return []hostCase{
		{
			id: caseNoDevice, name: "no device with a GPU allocated", setup: sys,
			env:  env("FAKE_NVML_BUSES", ""),
			want: onlyError, marker: errMarker,
		},
		{
			id: caseNoDevice, name: "no device and none allocated", setup: sys,
			env:  env("FAKE_NVML_BUSES", "", "BURNIN_RESOURCE_LIMITS", unsetEnv),
			want: []runner.Verdict{runner.VerdictSkip}, marker: `^` + prefix + `_SKIP: `,
		},
		{
			id: caseFewerDevices, name: "more GPUs allocated than visible", setup: sys,
			env:  env("BURNIN_RESOURCE_LIMITS", "amd.com/gpu=4"),
			want: errorOrFail, marker: anyMarker,
		},
		{
			id: caseToolNotFound, name: "no HSA runtime on the node", setup: sys,
			env:  env("CUDASHIM_DRIVER", "missing"),
			want: onlyError, marker: errMarker + `hipGetDeviceCount`,
		},
		{
			id: caseSIGTERM, name: "SIGTERM while the load runs", setup: sys,
			env:    env("BURNIN_DURATION_SECONDS", "60"),
			during: sigtermAfter(1500 * time.Millisecond),
			want:   onlyError,
		},
		{
			id: caseTimeout, name: "a kernel that never completes", setup: sys,
			env:      env("CUDASHIM_HANG", "1"),
			deadline: 12 * time.Second,
			want:     onlyError,
		},
		{
			id: caseTruncatedOutput, name: "the device stops answering part-way through the window", setup: sys,
			env:  env(fault...),
			want: errorOrFail, marker: anyMarker,
		},
		{
			id: caseFaultMidWindow, name: "an uncorrectable UMC error during the window", setup: sys,
			env:      env(),
			during:   amdSysfsWriteAfter(1500*time.Millisecond, bus, "ras/umc_err_count", "ue: 1\nce: 0\n"),
			want:     errorOrFail,
			positive: []string{"amd_ras_umc_ue_window"},
		},
		{
			id: caseFaultMidWindow, name: "a VRAM page retired during the window", setup: sys,
			env: env(),
			during: amdSysfsWriteAfter(1500*time.Millisecond, bus, "ras/gpu_vram_bad_pages",
				"0x00001234 : 0x00001000 : R\n"),
			want:     errorOrFail,
			positive: []string{"amd_bad_pages_window"},
		},
		{
			id: caseCounterUnreadable, name: "every RAS block unreadable", setup: amdSetups(sys,
				amdSysfsUnreadable(bus, "ras/umc_err_count"), amdSysfsUnreadable(bus, "ras/gfx_err_count"),
				amdSysfsUnreadable(bus, "ras/xgmi_wafl_err_count"), amdSysfsUnreadable(bus, "ras/pcie_bif_err_count"),
				amdSysfsUnreadable(bus, "ras/gpu_vram_bad_pages")),
			env:    env(),
			during: amdFatalKmsgAfter(1500*time.Millisecond, bus),
			want:   errorOrFail,
			absent: []string{"amd_ras_umc_ue_window", "amd_ras_umc_ce_window", "amd_ras_gfx_ue_window",
				"amd_bad_pages_window"},
		},
		{
			// A counter that went down (a reset in the window) is omitted, never
			// a negative or a zero.
			id: caseCounterUnreadable, name: "a RAS block that went down across the window",
			setup: amdSetups(sys, amdSysfsFile(bus, "ras/umc_err_count", "ue: 5\nce: 9\n")),
			env:   env(),
			during: amdDuring(amdSysfsWriteAfter(1500*time.Millisecond, bus, "ras/umc_err_count", "ue: 0\nce: 0\n"),
				amdFatalKmsgAfter(1500*time.Millisecond, bus)),
			want:   errorOrFail,
			absent: []string{"amd_ras_umc_ue_window", "amd_ras_umc_ce_window"},
		},
		{
			id: caseTelemetryMissing, name: "no amdgpu card in sysfs",
			env:    env(),
			during: amdFatalKmsgAfter(1500*time.Millisecond, bus),
			want:   errorOrFail,
			absent: []string{"amd_ras_umc_ue_window", "amd_ras_umc_ce_window", "amd_ras_gfx_ue_window",
				"amd_bad_pages_window"},
		},
	}
}

// amdBuiltTargets is the GPU_TARGETS a -rocm image bakes in: the stand-in
// runtime reports gfx942, so the offload gate lets the run reach its load.
var amdBuiltTargets = []string{`BURNIN_BUILT_TARGETS="gfx942"`}

func joinBuses(buses []string) string {
	out := ""
	for i, b := range buses {
		if i > 0 {
			out += ","
		}
		out += b
	}
	return out
}

func init() {
	measurands := []string{"h2d_bandwidth_gbs", "d2h_bandwidth_gbs", "d2d_bandwidth_gbs",
		"hostToDeviceBandwidthMaxGBs", "deviceToHostBandwidthMaxGBs", "deviceToDeviceBandwidthMaxGBs",
		"memory_bandwidth_gbs", "peer_read_bandwidth_gbs", "peer_write_bandwidth_gbs", "triad_iterations"}
	registerHostRunner(hostRunner{
		dir: "memory-bw-rocm", kind: "memory-bw", hip: true, sources: []string{"memory_bw_rocm.cc"},
		defines: amdBuiltTargets,
		env:     map[string]string{"BURNIN_DURATION_SECONDS": "4", "MEMORY_BW_BUFFER_MIB": "8"},
		cases:   amdHostCases("MEMORY_BW", []string{busA}),
	}, measurands...)
}
