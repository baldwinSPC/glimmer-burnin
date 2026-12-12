package metrics

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// The reference dashboard is queried by name, so a metric renamed here would
// leave a panel quietly empty. Every burnin_ series it mentions must be one the
// exporter declares.
func TestGrafanaDashboardOnlyQueriesDeclaredMetrics(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/grafana/burnin-fleet.json")
	if err != nil {
		t.Fatal(err)
	}
	var dash struct {
		Panels []struct {
			Title   string `json:"title"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatalf("dashboard is not valid JSON: %v", err)
	}
	if len(dash.Panels) == 0 {
		t.Fatal("dashboard has no panels")
	}

	declared := map[string]bool{}
	ch := make(chan *prometheus.Desc, 64)
	for _, c := range New().collectors {
		c.Describe(ch)
	}
	close(ch)
	re := regexp.MustCompile(`fqName: "(burnin_[a-z_]+)"`)
	for d := range ch {
		if m := re.FindStringSubmatch(d.String()); m != nil {
			declared[m[1]] = true
		}
	}
	if !declared["burnin_test_phase"] {
		t.Fatalf("could not read declared metric names: %v", declared)
	}

	use := regexp.MustCompile(`burnin_[a-z_]+`)
	for _, p := range dash.Panels {
		for _, tg := range p.Targets {
			for _, name := range use.FindAllString(tg.Expr, -1) {
				if !declared[name] {
					t.Errorf("panel %q queries %s, which the exporter does not declare", p.Title, name)
				}
			}
		}
	}
}
