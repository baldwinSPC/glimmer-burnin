package plan

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

func TestApplyManifestOnlyTouchesResultsThatReportAComponent(t *testing.T) {
	m, err := verdict.ParseManifest([]byte(`{"components": [{"metric": "biosVersion", "allowed": ["2.3.4"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tests := []Test{{Name: "fingerprint"}, {Name: "gemm"}}
	WithManifest(tests, &m)

	probe := runner.Parse("fingerprint-probe", "biosVersion=2.3.5\nacceleratorCount=8\n", 0)
	got, err := ApplyManifest(tests[0], probe)
	if err != nil {
		t.Fatal(err)
	}
	if got.Metrics["biosVersionConformant"] != "0" || got.Metrics[verdict.ManifestNonConformant] != "1" {
		t.Errorf("derived %v", got.Metrics)
	}

	gemm := runner.Parse("gemm-sweep", "achievedTflops=900\n", 0)
	got, _ = ApplyManifest(tests[1], gemm)
	if len(got.Metrics) != 1 {
		t.Errorf("a result reporting no component was changed: %v", got.Metrics)
	}

	got, _ = ApplyManifest(Test{Name: "none"}, probe)
	if _, ok := got.Metrics["biosVersionConformant"]; ok {
		t.Error("a test with no manifest derived conformance")
	}
}
