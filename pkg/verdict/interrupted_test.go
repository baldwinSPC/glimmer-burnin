package verdict

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func TestIsWindowedCount(t *testing.T) {
	rows := map[string]bool{
		"miscompares":       true,
		"nonfiniteCount":    true,
		"xidEvents":         true,
		"kernelFatalErrors": true,
		"deviceLost":        true,
		// A lifetime total: a partial reading is not a lower bound on anything.
		"eccErrors": contract.AggregationFor("eccErrors") == contract.AggSum,
		// Dimensional, or a floor/ceiling gauge.
		"gpuTempC":                  false,
		"elapsedS":                  false,
		"sustainedThroughputTflops": false,
		// Unregistered: no declared meaning.
		"myVendorFaults": false,
	}
	for name, want := range rows {
		if got := IsWindowedCount(name); got != want {
			t.Errorf("IsWindowedCount(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestInterruptedFaults(t *testing.T) {
	th := func(metric string, op contract.Comparison, val string) contract.Threshold {
		return contract.Threshold{Metric: metric, Comparison: op, Value: val}
	}
	rows := []struct {
		name       string
		metrics    map[string]string
		thresholds []contract.Threshold
		want       []string // metrics of the proven violations
	}{
		{"a count over its ceiling is proven",
			map[string]string{"xidEvents": "2"},
			[]contract.Threshold{th("xidEvents", contract.LTE, "1")},
			[]string{"xidEvents"}},
		{"a lost device is proven against deviceLost Equal 0",
			map[string]string{"deviceLost": "1"},
			[]contract.Threshold{th("deviceLost", contract.EQ, "0")},
			[]string{"deviceLost"}},
		{"a count past an Equal is proven",
			map[string]string{"miscompares": "3"},
			[]contract.Threshold{th("miscompares", contract.EQ, "0")},
			[]string{"miscompares"}},
		{"a count still short of an Equal is not — the rest of the window could reach it",
			map[string]string{"miscompares": "1"},
			[]contract.Threshold{th("miscompares", contract.EQ, "2")},
			nil},
		{"a count within its ceiling is not",
			map[string]string{"xidEvents": "1"},
			[]contract.Threshold{th("xidEvents", contract.LTE, "1")},
			nil},
		{"a floor is never proven by a partial count",
			map[string]string{"iterationsCompleted": "3"},
			[]contract.Threshold{th("iterationsCompleted", contract.GTE, "100")},
			nil},
		{"a gauge is never read, even under a ceiling",
			map[string]string{"gpuTempC": "99"},
			[]contract.Threshold{th("gpuTempC", contract.LTE, "85")},
			nil},
		{"a metric the interrupted execution did not report is not a fault",
			map[string]string{"xidEvents": "0"},
			[]contract.Threshold{th("miscompares", contract.EQ, "0"), th("xidEvents", contract.EQ, "0")},
			nil},
		{"only the proven gates are returned, with their own index",
			map[string]string{"xidEvents": "4", "miscompares": "0", "gpuTempC": "99"},
			[]contract.Threshold{th("gpuTempC", contract.LTE, "85"), th("miscompares", contract.EQ, "0"), th("xidEvents", contract.LTE, "2")},
			[]string{"xidEvents"}},
		{"nothing reported is nothing proven", nil,
			[]contract.Threshold{th("xidEvents", contract.EQ, "0")}, nil},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			got := InterruptedFaults(r.metrics, r.thresholds)
			if len(got) != len(r.want) {
				t.Fatalf("got %+v, want violations on %v", got, r.want)
			}
			for i, v := range got {
				if v.Metric != r.want[i] || v.Cause != CauseMeasurement {
					t.Errorf("violation %d = %+v, want a Measurement violation on %s", i, v, r.want[i])
				}
				if r.thresholds[v.Index].Metric != v.Metric {
					t.Errorf("violation %d points at threshold %d (%s)", i, v.Index, r.thresholds[v.Index].Metric)
				}
			}
		})
	}
}
