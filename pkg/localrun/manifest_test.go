package localrun

import (
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// Mirrors internal/controller's TestManifest_*: the manifest pinned on a test
// is applied to the parsed result before the thresholds see it.
func TestConformance_ManifestDerivesTheGatedMetric(t *testing.T) {
	m, err := verdict.ParseManifest([]byte(`{"components": [{"metric": "biosVersion", "allowed": ["2.3.4"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	gate := api.Threshold{Metric: "biosVersionConformant", Comparison: api.EQ, Value: "1"}
	for _, row := range []struct {
		stdout   string
		manifest *verdict.Manifest
		want     api.RunPhase
	}{
		{"biosVersion=2.3.4\n", &m, api.RunPassed},
		{"biosVersion=2.3.5\n", &m, api.RunFailed},
		{"biosVersion=2.3.4\n", nil, api.RunFailed}, // no manifest: nothing derived, fails closed
	} {
		pt := PlannedTest{Name: "fw", Spec: testSpec(gate), Required: true, Manifest: row.manifest}
		got := runOne(t, onePlan(pt, 0), &fakeRuntime{steps: []Execution{exits(0, row.stdout)}})
		if got.Phase != row.want {
			t.Errorf("%q with manifest %v: phase %s, want %s", row.stdout, row.manifest != nil, got.Phase, row.want)
		}
	}
}
