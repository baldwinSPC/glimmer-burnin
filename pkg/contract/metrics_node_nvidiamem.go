// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

// NVIDIA device-memory health in the node series (#952): ECC and the row
// remapper, read by nvidia-smi across every test's window.
func init() {
	registerNodeMetrics(
		Metric{
			Name: "nodeGpuEccCorrectedErrors", Unit: UnitNone,
			Description:  "increase of every NVIDIA GPU's volatile CORRECTED ECC count during the window, summed over GPUs. ECC doing its job, expected at a low rate on healthy HBM: bound it against a fleet baseline, never Equal 0. n/a on a part with no ECC subsystem; unreadable, so the gate fails, when ECC is switched off." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeGpuEccUncorrectedErrors", Unit: UnitNone,
			Description:  "increase of every NVIDIA GPU's volatile UNCORRECTED ECC count during the window, summed over GPUs: data the part could not protect. Gate Equal 0. n/a on a part with no ECC subsystem; unreadable, so the gate fails, when ECC is switched off." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeGpuRemapPending", Unit: UnitNone,
			Description:  "1 when any NVIDIA GPU reported a row remap awaiting a reset at any point in the window, else 0. Gate Equal 0, RequiredIfMeasurable (n/a on a part with no remapper)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
		Metric{
			Name: "nodeGpuRemapFailure", Unit: UnitNone,
			Description:  "1 when any NVIDIA GPU reported a FAILED row remap (no spare rows left) at any point in the window, else 0: a part to replace. Gate Equal 0, RequiredIfMeasurable (n/a on a part with no remapper)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
	)
}
