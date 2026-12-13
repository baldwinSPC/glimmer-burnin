package verdict

import "github.com/baldwinSPC/glimmer-burnin/pkg/contract"

// PeerSpreadCeilingPct is the default ceiling on a cross-device spread,
// (best − worst) / best × 100, for BaselineFreeGates.
//
// It is a deliberately LOOSE bound, and it is a judgement rather than a
// measurement: there is no baseline behind it, which is the point of these
// gates. Identical devices in one chassis, loaded in one window, agree to a few
// percent; one part ten percent behind its seven peers is a part to look at
// whatever the SKU's absolute numbers are. A site that has measured its own
// fleet should pin a tighter figure (docs/thresholds.md, "Measure, then pin").
const PeerSpreadCeilingPct = "10"

// ThermalMarginFloorC is the default floor on thermalMarginC: degrees below the
// device's own slowdown threshold. host-health samples a node that is not under
// load, so a part within this margin at idle is already at its limit. Like the
// spread ceiling it is a loose judgement, not a measurement.
const ThermalMarginFloorC = "5"

// spreadGateKinds says which built-in kinds print which spread. It is the set
// of runners that actually emit the metric — a gate on a metric no runner of the
// kind prints fails closed on every node, so this is an allow-list and not a
// guess.
var spreadGateKinds = map[contract.TestKind][]string{
	contract.KindGPUBurn:     {"sustainedClockSpreadPct"},
	contract.KindThermalSoak: {"sustainedClockSpreadPct"},
	contract.KindPowerSwing:  {"sustainedClockSpreadPct"},
	// fmaThroughputSpreadPct is deliberately absent. No published clockprobe
	// image prints it: the CUDA image named it in its spread table but never
	// stored the per-device figure it is a spread of, so device_fold.h omitted
	// it on every multi-device node, and the ROCm image does not name it at
	// all. A gate on it failed closed on healthy hardware (a 4x RTX PRO 6000
	// node: CLOCKPROBE_PASS, then "fmaThroughputSpreadPct was not reported").
	// The CUDA source now stores the figure; add the gate back here once the
	// clockprobe images every generated profile can resolve print it.
	contract.KindClockProbe: {"sustainedClockSpreadPct"},
	contract.KindGemmSweep:  {"gemmThroughputSpreadPct"},
	contract.KindFabricSoak: {"railBandwidthSpreadPct"},
	// Both p2p-link-soak images print these through the shared p2p_soak.h. A
	// single-device node skips rather than printing, and the window spread is
	// n/a on a one-window budget; RequiredIfMeasurable covers both.
	contract.KindP2PLinkSoak: {"p2pLinkBandwidthSpreadPct", "p2pLinkWindowSpreadPct"},
}

// BaselineFreeGates returns the thresholds that need no baseline for a built-in
// kind: gates whose reference is the node itself rather than a number somebody
// measured on a reference part. They apply on day one to any part.
//
//   - Peer spread: each cross-device spread the kind's runner prints, held under
//     PeerSpreadCeilingPct. These are RequiredIfMeasurable, because a spread is
//     n/a — a positive claim — on a single-device node, under MIG and on a
//     heterogeneous board; Required would fail every healthy single-GPU node.
//   - Fault counters: xidEvents Equal 0 for host-health, whose runner exists to
//     read it. The default applicability is kept, so a node whose kernel log
//     could not be read FAILS rather than being certified by an absent zero.
//   - Device-reported limits (host-health): temperature margin to the device's
//     own slowdown threshold, PCIe link width equal to the device maximum, and
//     enforced power limit at least the device default. All RequiredIfMeasurable.
//     Link GENERATION is emitted (pcieLinkGenDeficit) but not gated: an idle link
//     retrains to a lower generation, so a gate would fail healthy nodes.
//
// Unknown and custom kinds get nil: this project cannot say what somebody
// else's runner emits, and a gate on a metric it never prints fails every node.
// The result is a fresh slice the caller may extend or edit; Evaluate and
// ValidateThresholdsForKind treat it like any other thresholds.
//
// memory-bw is left out although hostToDeviceBandwidthSpreadPct exists: only
// its ROCm image prints it, the kind is shared across vendors, and an absent
// metric fails closed even under RequiredIfMeasurable.
//
// Nothing here needs a baseline, but the soak and clockprobe kinds are not given
// the device-limit gates: host-health is the runner that reads them.
func BaselineFreeGates(kind contract.TestKind) []contract.Threshold {
	var out []contract.Threshold
	for _, m := range spreadGateKinds[kind] {
		out = append(out, contract.Threshold{
			Metric:        m,
			Comparison:    contract.LTE,
			Value:         PeerSpreadCeilingPct,
			Applicability: contract.RequiredIfMeasurable,
		})
	}
	if kind == contract.KindMemoryStress {
		// Host-memory hardware incidents. Required: a run that did not report
		// the count has not shown the memory is clean.
		out = append(out, contract.Threshold{Metric: "memoryErrors", Comparison: contract.EQ, Value: "0"})
	}
	if kind == contract.KindHostHealth {
		out = append(out,
			contract.Threshold{Metric: "xidEvents", Comparison: contract.EQ, Value: "0"},
			// Device-reported limits. Each is n/a, declared by the runner, where
			// the driver does not expose the figure, so RequiredIfMeasurable
			// skips it there instead of failing the part forever.
			contract.Threshold{Metric: "thermalMarginC", Comparison: contract.GTE, Value: ThermalMarginFloorC, Applicability: contract.RequiredIfMeasurable},
			contract.Threshold{Metric: "pcieLinkWidthDeficit", Comparison: contract.EQ, Value: "0", Applicability: contract.RequiredIfMeasurable},
			contract.Threshold{Metric: "powerLimitRatioPct", Comparison: contract.GTE, Value: "100", Applicability: contract.RequiredIfMeasurable},
		)
	}
	return out
}
