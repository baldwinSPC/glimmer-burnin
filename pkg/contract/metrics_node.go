package contract

import "sort"

// The node-telemetry window aggregates (#949): one number per test window,
// folded by pkg/nodetelemetry from the node sampler's series, so a profile can
// gate a node's own CPU, DRAM, NVMe, NIC and GPU readings taken while a soak
// had it loaded. Every name starts "node" so it cannot collide with the same
// measurand a runner reports about its own devices (nicTempC, gpuTempC).
//
// Each source registers its metrics from its OWN file (metrics_node_<source>.go)
// through registerNodeMetrics, so sources built in parallel never edit the same
// lines. pkg/nodetelemetry's TestFieldMetricsAreRegistered holds every field's
// metric to an entry here with the matching aggregation.

// registerNodeMetrics adds node-telemetry metrics to the registry. A duplicate
// panics: registration runs in init, so it fails every test binary.
func registerNodeMetrics(ms ...Metric) {
	for _, m := range ms {
		if _, dup := registry[m.Name]; dup {
			panic("contract: node metric registered twice: " + m.Name)
		}
		registry[m.Name] = m
		nodeMetrics[m.Name] = true
	}
}

// nodeMetrics is every name registerNodeMetrics added. Their consumer promise
// is written out in metrics_node*_test.go, one file per source, rather than in
// TestRegistryContainsTheNamesConsumersDependOn, so parallel sources do not
// edit one table.
var nodeMetrics = map[string]bool{}

// nodeAggregateNote is appended to every node metric's description: what n/a
// means for it.
const nodeAggregateNote = " Read by the node-telemetry sampler during the test's window; n/a when this node does not have the source, and omitted (so any gate on it fails closed) when the source exists and its read failed, with the reason in the test's evidence."

// NodeTelemetryMetrics returns the names registered as node-telemetry window
// aggregates, sorted.
func NodeTelemetryMetrics() []string {
	out := make([]string, 0, len(nodeMetrics))
	for n := range nodeMetrics {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
