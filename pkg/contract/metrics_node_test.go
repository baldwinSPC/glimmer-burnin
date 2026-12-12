package contract

import "testing"

// nodeMetricPromises is every node-telemetry metric a consumer may depend on,
// by source file. A source adds its own map in its own metrics_node_<source>_test.go
// init, so sources built in parallel do not edit one table.
var nodeMetricPromises = map[string]struct {
	unit Unit
	use  ThresholdUse
	agg  Aggregation
}{}

func promiseNodeMetrics(m map[string]struct {
	unit Unit
	use  ThresholdUse
	agg  Aggregation
}) {
	for k, v := range m {
		nodeMetricPromises[k] = v
	}
}

// TestNodeMetricsConsumersDependOn is TestRegistryContainsTheNamesConsumersDependOn
// for the node-telemetry metrics, both ways round.
func TestNodeMetricsConsumersDependOn(t *testing.T) {
	for name, w := range nodeMetricPromises {
		m, ok := Lookup(name)
		if !ok {
			t.Errorf("node metric %q is not registered", name)
			continue
		}
		if m.Unit != w.unit || m.ThresholdUse != w.use || m.Aggregation != w.agg {
			t.Errorf("node metric %q is %s/%s/%s, promised %s/%s/%s", name, m.Unit, m.ThresholdUse, m.Aggregation, w.unit, w.use, w.agg)
		}
	}
	for name := range nodeMetrics {
		if _, ok := nodeMetricPromises[name]; !ok {
			t.Errorf("node metric %q is registered but not promised in a metrics_node*_test.go", name)
		}
	}
}
