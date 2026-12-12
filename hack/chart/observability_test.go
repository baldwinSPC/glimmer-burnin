package chart

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/internal/metrics"
)

// The dashboard and the alerts are queries over metric NAMES, and a renamed
// metric turns a panel into an empty graph and an alert into one that can never
// fire, with nothing failing. This pins every burnin_operator_ name they use to
// a series the operator actually exports.
func TestShippedDashboardAndAlertsNameRealSeries(t *testing.T) {
	exported := map[string]bool{}
	for _, n := range metrics.Operator.Names() {
		exported[n] = true
	}

	dash := read(t, "deploy/charts/glimmer-burnin/dashboards/operator.json")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(dash), &parsed); err != nil {
		t.Fatalf("dashboards/operator.json is not valid JSON: %v", err)
	}

	name := regexp.MustCompile(`burnin_operator_[a-z_]+`)
	for file, body := range map[string]string{
		"dashboards/operator.json":      dash,
		"templates/prometheusrule.yaml": read(t, "deploy/charts/glimmer-burnin/templates/prometheusrule.yaml"),
	} {
		found := name.FindAllString(body, -1)
		if len(found) == 0 {
			t.Errorf("%s references no burnin_operator_ series", file)
		}
		for _, n := range found {
			if !exported[n] {
				t.Errorf("%s uses %s, which the operator does not export (exported: %s)",
					file, n, strings.Join(metrics.Operator.Names(), ", "))
			}
		}
	}
}

// Both are opt-in. A chart that ships alert rules or a dashboard by default
// would fail on every cluster without the Prometheus Operator's CRD.
func TestObservabilityIsOptIn(t *testing.T) {
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	for _, key := range []string{"prometheusRule:", "grafanaDashboard:"} {
		i := strings.Index(values, key)
		if i < 0 {
			t.Fatalf("values.yaml has no %s", key)
		}
		if !strings.Contains(values[i:min(len(values), i+600)], "enabled: false") {
			t.Errorf("%s must default to enabled: false", key)
		}
	}
}
