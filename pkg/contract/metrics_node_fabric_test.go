// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

func init() {
	promiseNodeMetrics(map[string]struct {
		unit Unit
		use  ThresholdUse
		agg  Aggregation
	}{
		"nodeFabricErrors":     {UnitNone, ThresholdUseAcceptance, AggSum},
		"nodeFabricOpticTempC": {UnitCelsius, ThresholdUseAcceptance, AggMax},
	})
}
