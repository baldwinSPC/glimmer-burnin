package controller

import (
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// A threshold written on a vendor-neutral alias (pkg/contract/aliases.go) is
// satisfied by its canonical metric on the Pair path, and still counts as
// missing when neither name was reported.
func TestMissingThresholdMetricResolvesAliases(t *testing.T) {
	ths := []burninv1alpha1.Threshold{{Metric: "acceleratorFaultEvents", Comparison: burninv1alpha1.EQ, Value: "0"}}
	if missingThresholdMetric(runner.Result{Metrics: map[string]string{"xidEvents": "0"}}, ths) {
		t.Error("alias reported under its canonical name was called missing")
	}
	if missingThresholdMetric(runner.Result{Unmeasurable: map[string]bool{"xidEvents": true}}, ths) {
		t.Error("alias declared unmeasurable under its canonical name was called missing")
	}
	if !missingThresholdMetric(runner.Result{Metrics: map[string]string{}}, ths) {
		t.Error("alias with nothing reported was not called missing")
	}
}

// The soak early-stop proof reads the aggregated canonical value for an alias.
func TestMonotoneBreachResolvesAliases(t *testing.T) {
	th := burninv1alpha1.Threshold{Metric: "acceleratorFaultEvents", Comparison: burninv1alpha1.EQ, Value: "0"}
	if !monotoneBreach(map[string]string{"xidEvents": "2"}, th) {
		t.Error("a Sum past an Equal 0 gate written on the alias was not recognised as unrecoverable")
	}
	if monotoneBreach(map[string]string{"xidEvents": "0"}, th) {
		t.Error("a Sum still at the gate was called a breach")
	}
}

// #685: a gate on a deprecated ib* link name and one on its fabricLink*
// replacement are satisfied by the same results on the Pair path, whichever of
// the two names the runner reported.
func TestMissingThresholdMetricResolvesDeprecatedNamesBothWays(t *testing.T) {
	for _, metrics := range []map[string]string{
		{"ibSymbolErrorsDelta": "0", "fabricLinkSymbolErrorsDelta": "0"},
		{"fabricLinkSymbolErrorsDelta": "0"},
		{"ibSymbolErrorsDelta": "0"},
	} {
		for _, name := range []string{"ibSymbolErrorsDelta", "fabricLinkSymbolErrorsDelta"} {
			ths := []burninv1alpha1.Threshold{{Metric: name, Comparison: burninv1alpha1.EQ, Value: "0"}}
			if missingThresholdMetric(runner.Result{Metrics: metrics}, ths) {
				t.Errorf("%s on %v was called missing", name, metrics)
			}
		}
	}
}
