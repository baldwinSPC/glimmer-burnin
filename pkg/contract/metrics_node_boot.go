// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

// The node agent's boot record as run evidence (#647). Not a sampler field:
// the agent counts it from the unclean stops it persisted across boots and
// reports it on a window opened with the run's start (pkg/nodeagent/boots.go).
func init() {
	registerNodeMetrics(
		Metric{
			Name: "nodeUncleanStops", Unit: UnitNone,
			Description: "how many boots of this node ended WITHOUT the node agent's clean stop (a crash, a power cut or a hard lock) since the run started, " +
				"from the agent's persisted boot record. Each window reports the whole run so far, so a node that came back from a lock-up fails an `Equal 0` gate on every later test. " +
				"Reported only by the node agent's window (spec.nodeAgent), never by `burnin run`. OMITTED, never zero, when the record does not cover the whole run " +
				"(no boot id, an agent or state file newer than the run), so a gate on it fails closed; the reason is in the window sidecar's log.",
			Aggregation:  AggMax,
			Combination:  CombineSum,
			ThresholdUse: ThresholdUseAcceptance,
			FaultCounter: true,
		},
	)
}
