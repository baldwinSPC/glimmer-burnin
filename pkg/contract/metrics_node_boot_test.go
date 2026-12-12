// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

func init() {
	promiseNodeMetrics(map[string]struct {
		unit Unit
		use  ThresholdUse
		agg  Aggregation
	}{
		"nodeUncleanStops": {UnitNone, ThresholdUseAcceptance, AggMax},
	})
}
