// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

// Per-block amdgpu RAS deltas (#953).
//
// Every -rocm runner reads /sys/class/drm/cardN/device/ras/<block>_err_count
// before and after its test (runners/*-rocm/amd_ras.h) and prints, per block,
// the ue, ce and de delta over that window, summed across the cards it drove:
// amd_ras_umc_ue_window, which pkg/runner spells amdRasUmcUeWindow. The block
// is part of the name because WHERE an error landed is the finding: a UMC
// error is HBM, a PCIE_BIF one is the host link, an XGMI_WAFL one is the
// fabric between parts.
//
// The set is BOUNDED, for the reason the message-size families are (sweep.go):
// every registered name becomes a Prometheus series. AMDRASBlocks is the
// kernel's own list (ras_block_string in drivers/gpu/drm/amd/amdgpu/amdgpu_ras.c)
// and a block the kernel adds later is still printed and still judged by the
// runner, but stays unregistered until it is added here.
//
// The runner FAILS on a rising ue or de itself, in its exit code, so no sample
// has to gate these for a node to fail; a profile may still gate a block's ce
// (corrected errors are ECC doing its job, and a ceiling needs a fleet's own
// baseline). All of them are per-window DELTAS, so they Sum across a segmented
// soak's windows and across the ranks of a Group.

// AMDRASBlocks are the amdgpu RAS block names, as they appear in the sysfs
// file names, in the kernel's order.
var AMDRASBlocks = []string{
	"umc", "sdma", "gfx", "mmhub", "athub", "pcie_bif", "hdp", "xgmi_wafl", "df", "smn",
	"sem", "mp0", "mp1", "fuse", "mca", "vcn", "jpeg", "ih", "mpio",
}

// amdRASCounters are the three per-block counters and what each one counts.
var amdRASCounters = []struct{ raw, camel, what string }{
	{"ue", "Ue", "UNCORRECTABLE errors (ue). A rise fails the node in the runner's own exit code"},
	{"ce", "Ce", "CORRECTED errors (ce). Recorded, never failed by the runner: gate it only with a ceiling from your fleet's own baseline"},
	{"de", "De", "DEFERRED errors (de): uncorrectable errors that were poisoned rather than consumed. Printed only where the kernel prints a de line (UMC). A rise fails the node in the runner's own exit code"},
}

// AMDRASMetric returns the registered name for one block's counter ("ue", "ce"
// or "de"): amdRas<Block><Counter>Window.
func AMDRASMetric(block, counter string) string {
	name := "amdRas"
	upper := true
	for _, r := range block {
		if r == '_' {
			upper = true
			continue
		}
		if upper && r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		upper = false
		name += string(r)
	}
	for _, c := range amdRASCounters {
		if c.raw == counter {
			return name + c.camel + "Window"
		}
	}
	return ""
}

func init() {
	for _, b := range AMDRASBlocks {
		for _, c := range amdRASCounters {
			name := AMDRASMetric(b, c.raw)
			registry[name] = Metric{
				Name: name, Unit: UnitNone,
				Description: "count of " + c.what + " in the amdgpu RAS block " + b + " (ras/" + b +
					"_err_count) during the test's own window, summed over every card the test drove. " +
					"A per-window DELTA: a segmented soak sums its windows. Omitted when the block could " +
					"not be read at both ends, never zeroed",
				Aggregation:  AggSum,
				Combination:  CombineSum,
				ThresholdUse: ThresholdUseAcceptance,
			}
		}
	}
	registry["amdRasWorstCard"] = Metric{
		Name: "amdRasWorstCard", Unit: UnitNone,
		Description: "the card (its PCI address) whose amdgpu RAS counters rose most during the window, " +
			"uncorrectable and deferred first, corrected second; printed only when some block rose. A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	}
}
