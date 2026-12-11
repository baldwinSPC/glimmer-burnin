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

// spreadGateKinds says which built-in kinds print which spread. It is the set
// of runners that actually emit the metric — a gate on a metric no runner of the
// kind prints fails closed on every node, so this is an allow-list and not a
// guess.
var spreadGateKinds = map[contract.TestKind][]string{
	contract.KindGPUBurn:     {"sustainedClockSpreadPct"},
	contract.KindThermalSoak: {"sustainedClockSpreadPct"},
	contract.KindPowerSwing:  {"sustainedClockSpreadPct"},
	contract.KindClockProbe:  {"sustainedClockSpreadPct", "fmaThroughputSpreadPct"},
	contract.KindGemmSweep:   {"gemmThroughputSpreadPct"},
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
// NOT YET COVERED (they need metrics no runner prints today): temperature
// margin against the device-reported slowdown threshold, and link width and
// speed against the device maximum. Enforced-versus-default power limit exists
// as powerLimitRatioPct but is omitted, not n/a, on a driver that hides the
// limits, so a default gate on it would fail those parts forever.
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
	if kind == contract.KindHostHealth {
		out = append(out, contract.Threshold{Metric: "xidEvents", Comparison: contract.EQ, Value: "0"})
	}
	return out
}
