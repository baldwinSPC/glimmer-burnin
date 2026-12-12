// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

// Host machine checks and the Grace power meters in the node series (#951).
func init() {
	registerNodeMetrics(
		Metric{
			Name: "nodeMceCorrectedErrors", Unit: UnitNone,
			Description:  "kernel log lines reporting a CORRECTED hardware error during the window (x86 machine-check bank records and events logged, GHES corrected, EDAC CE), classified by pkg/kernsig. Lines, not events: one error can print more than one. Needs /dev/kmsg and the platform's machine-check reporting path." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeMceUncorrectedErrors", Unit: UnitNone,
			Description:  "kernel log lines reporting an UNCORRECTED hardware error during the window (x86 machine-check exceptions and UC bank records, GHES recoverable or fatal, EDAC UE, memory_failure), classified by pkg/kernsig. Gate Equal 0." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeGracePowerW", Unit: UnitWatts,
			Description:  "the highest per-socket NVIDIA Grace power during the window, from the ACPI power meter labelled \"Grace Power Socket N\" (the chip including its LPDDR)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseEvidence,
		},
	)
}
