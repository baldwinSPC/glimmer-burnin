// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

func init() {
	promiseNodeMetrics(map[string]struct {
		unit Unit
		use  ThresholdUse
		agg  Aggregation
	}{
		"nodeGpuEccCorrectedErrors":   {UnitNone, ThresholdUseAcceptance, AggSum},
		"nodeGpuEccUncorrectedErrors": {UnitNone, ThresholdUseAcceptance, AggSum},
		"nodeGpuRemapPending":         {UnitNone, ThresholdUseAcceptance, AggMax},
		"nodeGpuRemapFailure":         {UnitNone, ThresholdUseAcceptance, AggMax},
	})
}
