// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

// The fabric node-telemetry source (#948, pkg/nodetelemetry/fabric.go).
func init() {
	registerNodeMetrics(
		Metric{
			Name: "nodeFabricErrors", Unit: UnitNone,
			Description:  "the increase during the window of every ACTIVE RDMA port's error-class counters (internal/fabriccounters: port error counters, post-FEC frame errors, uncorrectable FEC blocks), summed over the node's ports. The node-wide view; a fabric test's own fabricErrorDelta covers the ports it exercised." + nodeAggregateNote,
			Aggregation:  AggSum,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
		Metric{
			Name: "nodeFabricOpticTempC", Unit: UnitCelsius,
			Description:  "the hottest pluggable module temperature on any ACTIVE RDMA port sampled during the window, from the module EEPROM (needs CAP_NET_ADMIN)." + nodeAggregateNote,
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
	)
}
