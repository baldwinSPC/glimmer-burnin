package plan

import (
	"strings"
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

func TestPerModelManifestIsChosenByTheCatalogModel(t *testing.T) {
	byModel, err := ParseModelManifests(map[string]string{
		"NVIDIA-H100-SXM5-80GB": `{"components": [{"metric": "gpuVbiosVersions", "allowed": ["96.00.89.00.01"]}]}`,
		"default":               `{"components": [{"metric": "biosVersion", "allowed": ["2.3.4"]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	tests := []Test{{Name: "fw"}}
	WithModelManifests(tests, byModel)

	h100 := runner.Parse("fingerprint-probe",
		"acceleratorModels=NVIDIA H100 SXM5 80GB,NVIDIA H100 SXM5 80GB\ngpuVbiosVersions=96.00.89.00.01\nbiosVersion=9\n", 0)
	got, _ := ApplyManifest(tests[0], h100)
	if got.Metrics["gpuVbiosVersionsConformant"] != "1" {
		t.Errorf("H100 manifest not applied: %v", got.Metrics)
	}
	if _, ok := got.Metrics["biosVersionConformant"]; ok {
		t.Error("the default manifest was applied as well as the model's")
	}

	cpuOnly := runner.Parse("fingerprint-probe", "biosVersion=2.3.4\n", 0)
	if got, _ := ApplyManifest(tests[0], cpuOnly); got.Metrics["biosVersionConformant"] != "1" {
		t.Errorf("default not applied to a node with no accelerator: %v", got.Metrics)
	}

	mixed := runner.Parse("fingerprint-probe",
		"acceleratorModels=NVIDIA H100 SXM5 80GB,NVIDIA B200\ngpuVbiosVersions=96.00.89.00.01\n", 0)
	got, _ = ApplyManifest(tests[0], mixed)
	if _, ok := got.Metrics["gpuVbiosVersionsConformant"]; ok || !strings.Contains(got.Metrics[verdict.ManifestDetail], "more than one") {
		t.Errorf("two models on a node: %v", got.Metrics)
	}

	if _, err := ParseModelManifests(map[string]string{
		"NVIDIA H100": `{"components": [{"metric": "biosVersion", "allowed": ["1"]}]}`,
		"NVIDIA-H100": `{"components": [{"metric": "biosVersion", "allowed": ["2"]}]}`,
	}); err == nil {
		t.Error("two keys for one model were accepted")
	}
}
