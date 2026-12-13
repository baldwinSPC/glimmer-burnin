// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// p2p-link-soak-rocm on the host harness: two stand-in devices one XGMI hop
// apart, each with an amdgpu sysfs card whose ras/xgmi_wafl_err_count is the
// link counter its gates read (xgmi_ras.h).
func init() {
	buses := []string{busA, busB}
	sys := amdSysfsTree(buses...)
	cases := amdHostCases("P2P_LINK_SOAK", buses)
	twoGPUs := map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/sys", "FAKE_NVML_BUSES": busA + "," + busB,
		"BURNIN_RESOURCE_LIMITS": "amd.com/gpu=2"}
	with := func(kv ...string) map[string]string {
		out := map[string]string{}
		for k, v := range twoGPUs {
			out[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	linkKeys := []string{"p2p_link_errors", "p2p_link_uncorrected_errors"}
	cases = append(cases,
		hostCase{
			// A pair test on one device has no link: a positive Skip.
			id: caseFewerDevices, name: "one device, nothing to pair", setup: amdSysfsTree(busA),
			env:  with("FAKE_NVML_BUSES", busA, "BURNIN_RESOURCE_LIMITS", "amd.com/gpu=1"),
			want: []runner.Verdict{runner.VerdictSkip}, marker: `^P2P_LINK_SOAK_SKIP: `,
		},
		hostCase{
			id: caseFaultMidWindow, name: "an uncorrectable XGMI link error during the soak", setup: sys,
			env:      with(),
			during:   amdSysfsWriteAfter(1500*time.Millisecond, busB, "ras/xgmi_wafl_err_count", "ue: 1\nce: 0\n"),
			want:     errorOrFail,
			positive: []string{"p2p_link_uncorrected_errors"},
		},
		hostCase{
			id: caseCounterUnreadable, name: "one device's XGMI counter unreadable",
			setup: amdSetups(sys, amdSysfsUnreadable(busB, "ras/xgmi_wafl_err_count")),
			env:   with(), want: errorOrFail, absent: linkKeys,
			during: amdFatalKmsgAfter(1500*time.Millisecond, busA),
		},
		hostCase{
			id: caseCounterUnreadable, name: "an XGMI counter cut short mid-line",
			setup: amdSetups(sys, amdSysfsFile(busA, "ras/xgmi_wafl_err_count", "ue: ")),
			env:   with(), want: errorOrFail, absent: linkKeys,
			during: amdFatalKmsgAfter(1500*time.Millisecond, busA),
		},
	)
	registerHostRunner(hostRunner{
		dir: "p2p-link-soak-rocm", kind: "p2p-link-soak", hip: true, sources: []string{"p2p_link_soak_rocm.cc"},
		defines: amdBuiltTargets,
		env:     map[string]string{"BURNIN_DURATION_SECONDS": "4", "BURNIN_P2P_BUFFER_MB": "4"},
		cases:   cases,
	}, "p2p_link_min_bandwidth_gbs", "p2p_miscompares", "p2p_link_bandwidth_spread_pct", "p2p_link_window_spread_pct",
		"p2p_cycles", "p2p_windows")
}
