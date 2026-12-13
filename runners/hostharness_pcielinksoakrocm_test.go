// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"time"
)

// pcie-link-soak-rocm on the host harness: the link speed, width and AER
// totals it samples come from the amdgpu sysfs tree (pcie_link.h), at both
// ends of the device's link.
func init() {
	bus := busA
	sys := amdSysfsTree(bus)
	cases := amdHostCases("PCIE_LINK_SOAK", []string{bus})
	one := map[string]string{"BURNIN_SYSFS_ROOT": "{dir}/sys", "FAKE_NVML_BUSES": bus,
		"BURNIN_RESOURCE_LIMITS": "amd.com/gpu=1"}
	aer := []string{"pcie_aer_correctable", "pcie_aer_uncorrectable", "pcie_aer_correctable_per_hour"}
	cases = append(cases,
		hostCase{
			id: caseFaultMidWindow, name: "the link trains down to x8 during the soak", setup: sys, env: one,
			during:   amdSysfsWriteAfter(1500*time.Millisecond, bus, "current_link_width", "8\n"),
			want:     errorOrFail,
			positive: []string{"pcie_link_degraded_samples"},
		},
		hostCase{
			id: caseFaultMidWindow, name: "an uncorrectable AER error during the soak", setup: sys, env: one,
			during: amdSysfsWriteAfter(1500*time.Millisecond, bus, "aer_dev_fatal",
				"Undefined 0\nTOTAL_ERR_FATAL 1\n"),
			want:     errorOrFail,
			positive: []string{"pcie_aer_uncorrectable"},
		},
		hostCase{
			id: caseCounterUnreadable, name: "the AER totals cannot be read",
			setup: amdSetups(sys, amdSysfsUnreadable(bus, "aer_dev_correctable"),
				amdSysfsUnreadable(bus, "aer_dev_nonfatal"), amdSysfsUnreadable(bus, "aer_dev_fatal")),
			env: one, want: errorOrFail, absent: aer,
			during: amdFatalKmsgAfter(1500*time.Millisecond, bus),
		},
		hostCase{
			id: caseCounterUnreadable, name: "an AER file cut off before its first count", setup: amdSetups(sys,
				amdSysfsFile(bus, "aer_dev_correctable", "RxErr ")),
			env: one, want: errorOrFail, absent: []string{"pcie_aer_correctable", "pcie_aer_correctable_per_hour"},
			during: amdFatalKmsgAfter(1500*time.Millisecond, bus),
		},
	)
	registerHostRunner(hostRunner{
		dir: "pcie-link-soak-rocm", kind: "pcie-link-soak", hip: true, sources: []string{"pcie_link_soak_rocm.cc"},
		defines: amdBuiltTargets,
		env: map[string]string{"BURNIN_DURATION_SECONDS": "5", "BURNIN_PCIE_SAMPLE_S": "1",
			"BURNIN_PCIE_CHUNK_MIB": "4", "BURNIN_PCIE_WARMUP_S": "0"},
		cases: cases,
	}, "pcie_bandwidth_min_gbs", "pcie_h2d_min_gbs", "pcie_d2h_min_gbs", "pcie_h2d_mean_gbs", "pcie_d2h_mean_gbs",
		"pcie_bandwidth_drift_pct", "pcie_copy_miscompares", "pcie_link_downgrades", "pcie_link_degraded_samples",
		"pcie_link_samples", "pcie_aer_correctable", "pcie_aer_uncorrectable")
}
