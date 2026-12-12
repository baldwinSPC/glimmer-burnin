package verdict

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func mustManifest(t *testing.T, js string) Manifest {
	t.Helper()
	m, err := ParseManifest([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const twoComponents = `{"components": [
	{"metric": "biosVersion", "allowed": ["2.3.4", "2.3.5"]},
	{"metric": "gpuVbiosVersions", "allowed": ["96.00.89.00.01"]}
]}`

func TestManifestConformingNode(t *testing.T) {
	m := mustManifest(t, twoComponents)
	in := map[string]string{"biosVersion": "2.3.5", "gpuVbiosVersions": "96.00.89.00.01"}
	got, un, err := ApplyManifest(m, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"biosVersionConformant": "1", "gpuVbiosVersionsConformant": "1", ManifestNonConformant: "0"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got[ManifestDetail]; ok || len(un) != 0 {
		t.Errorf("a conforming node carries detail %q / unmeasurable %v", got[ManifestDetail], un)
	}
	if len(in) != 2 {
		t.Error("ApplyManifest modified its input")
	}
}

func TestManifestEveryElementOfAListMustBeAllowed(t *testing.T) {
	m := mustManifest(t, twoComponents)
	got, _, err := ApplyManifest(m, map[string]string{
		"biosVersion":      "2.3.4",
		"gpuVbiosVersions": "96.00.74.00.0B,96.00.89.00.01",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["gpuVbiosVersionsConformant"] != "0" || got[ManifestNonConformant] != "1" {
		t.Errorf("one disallowed VBIOS among two: got conformant %q, nonConformant %q",
			got["gpuVbiosVersionsConformant"], got[ManifestNonConformant])
	}
	if d := got[ManifestDetail]; !strings.Contains(d, "96.00.74.00.0B") || strings.Contains(d, "biosVersion:") {
		t.Errorf("detail %q should name only the offending value", d)
	}
	out := Evaluate(got, nil, []contract.Threshold{{Metric: ManifestNonConformant, Comparison: contract.EQ, Value: "0"}})
	if out.Passed {
		t.Error("manifestNonConformant Equal 0 passed a non-conforming node")
	}
}

func TestManifestComparesTheVersionOfIdPairs(t *testing.T) {
	m := mustManifest(t, `{"components": [{"metric": "nvmeFirmwareRevisions", "allowed": ["GDC7102Q"]}]}`)
	got, _, err := ApplyManifest(m, map[string]string{"nvmeFirmwareRevisions": "nvme0=GDC7102Q,nvme1=GDC7102Q"}, nil)
	if err != nil || got["nvmeFirmwareRevisionsConformant"] != "1" {
		t.Errorf("conformant pairs: got %q, err %v", got["nvmeFirmwareRevisionsConformant"], err)
	}
	got, _, _ = ApplyManifest(m, map[string]string{"nvmeFirmwareRevisions": "nvme0=GDC7102Q,nvme1=GDC7202Q"}, nil)
	if got["nvmeFirmwareRevisionsConformant"] != "0" || !strings.Contains(got[ManifestDetail], "GDC7202Q") {
		t.Errorf("one drive off-manifest: got %q, detail %q", got["nvmeFirmwareRevisionsConformant"], got[ManifestDetail])
	}
}

func TestManifestFailsClosed(t *testing.T) {
	m := mustManifest(t, twoComponents)

	// Not reported: nothing derived, and the node-wide count is withheld.
	got, un, _ := ApplyManifest(m, map[string]string{"biosVersion": "2.3.4"}, nil)
	if _, ok := got["gpuVbiosVersionsConformant"]; ok || un["gpuVbiosVersionsConformant"] {
		t.Error("a component the runner never reported derived a conformance")
	}
	if _, ok := got[ManifestNonConformant]; ok || un[ManifestNonConformant] {
		t.Error("manifestNonConformant was derived over a component nobody looked at")
	}
	for _, app := range []contract.Applicability{contract.Required, contract.RequiredIfMeasurable} {
		out := Evaluate(got, un, []contract.Threshold{{Metric: ManifestNonConformant, Comparison: contract.EQ, Value: "0", Applicability: app}})
		if out.Passed {
			t.Errorf("%s gate passed with a component unreported", app)
		}
	}

	// Declared unmeasurable: propagates, so only RequiredIfMeasurable excuses it.
	got, un, _ = ApplyManifest(m, map[string]string{"gpuVbiosVersions": "96.00.89.00.01"}, map[string]bool{"biosVersion": true})
	if !un["biosVersionConformant"] || !un[ManifestNonConformant] {
		t.Errorf("unmeasurable did not propagate: %v", un)
	}
	if out := Evaluate(got, un, []contract.Threshold{{Metric: "biosVersionConformant", Comparison: contract.EQ, Value: "1"}}); out.Passed {
		t.Error("Required gate passed on an unmeasurable component")
	}
	out := Evaluate(got, un, []contract.Threshold{{Metric: "biosVersionConformant", Comparison: contract.EQ, Value: "1", Applicability: contract.RequiredIfMeasurable}})
	if !out.Passed || len(out.NotEvaluated) != 1 {
		t.Errorf("RequiredIfMeasurable on an unmeasurable component: passed=%v notEvaluated=%v", out.Passed, out.NotEvaluated)
	}

	// An empty value names no version and is not conformant.
	got, _, _ = ApplyManifest(m, map[string]string{"biosVersion": " ", "gpuVbiosVersions": "96.00.89.00.01"}, nil)
	if got["biosVersionConformant"] != "0" {
		t.Errorf("empty biosVersion: conformant = %q, want 0", got["biosVersionConformant"])
	}
}

func TestManifestRefusesARunnerReportingWhatItDerives(t *testing.T) {
	m := mustManifest(t, twoComponents)
	got, un, err := ApplyManifest(m, map[string]string{
		"biosVersion": "9.9.9", "biosVersionConformant": "1", "gpuVbiosVersions": "96.00.89.00.01",
	}, nil)
	if err == nil {
		t.Fatal("no error for a runner-reported derived name")
	}
	if _, ok := got["biosVersionConformant"]; ok || un["biosVersionConformant"] {
		t.Error("the runner's own conformance claim survived")
	}
	if _, ok := got[ManifestNonConformant]; ok {
		t.Error("the node-wide count was derived despite a withheld component")
	}
}

func TestParseManifestRefusals(t *testing.T) {
	for name, js := range map[string]string{
		"empty":          `{"components": []}`,
		"unknown field":  `{"components": [{"metric": "biosVersion", "alowed": ["1"]}]}`,
		"no allowed":     `{"components": [{"metric": "biosVersion", "allowed": []}]}`,
		"bad name":       `{"components": [{"metric": "bios_version", "allowed": ["1"]}]}`,
		"duplicate":      `{"components": [{"metric": "biosVersion", "allowed": ["1"]}, {"metric": "biosVersion", "allowed": ["2"]}]}`,
		"comma in value": `{"components": [{"metric": "biosVersion", "allowed": ["1,2"]}]}`,
		"= in value":     `{"components": [{"metric": "biosVersion", "allowed": ["nvme0=1"]}]}`,
		"blank value":    `{"components": [{"metric": "biosVersion", "allowed": [" "]}]}`,
		"reserved n/a":   `{"components": [{"metric": "biosVersion", "allowed": ["N/A"]}]}`,
		"trailing":       `{"components": [{"metric": "biosVersion", "allowed": ["1"]}]} {}`,
	} {
		if _, err := ParseManifest([]byte(js)); err == nil {
			t.Errorf("%s: accepted %s", name, js)
		}
	}
}

// The derived names a firmware manifest produces are registered as gateable
// counters, and the version labels they read are registered as Evidence, so
// the linter sends an author from the label to the conformance figure.
func TestFirmwareConformanceNamesAreRegistered(t *testing.T) {
	for _, metric := range []string{"biosVersion", "bmcFirmwareVersion", "gpuVbiosVersions", "nicFirmwareVersions", "nvmeFirmwareRevisions", "gpuInforomVersions"} {
		if contract.SafeToThresholdOn(metric) {
			t.Errorf("%s is a label and must be Evidence", metric)
		}
		if !contract.SafeToThresholdOn(ConformanceMetric(metric)) {
			t.Errorf("%s is not registered as gateable", ConformanceMetric(metric))
		}
	}
	if !contract.SafeToThresholdOn(ManifestNonConformant) || contract.SafeToThresholdOn(ManifestDetail) {
		t.Error("manifestNonConformant must be gateable and manifestDetail Evidence")
	}
}

// A manifest may name any registered label — cpuModel, nvmeModels — and the
// linter must not call a gate on the derived figure an unregistered name.
func TestLintAcceptsDerivedConformanceOfRegisteredMetrics(t *testing.T) {
	for _, metric := range []string{"cpuModelConformant", "nvmeModelsConformant"} {
		problems := ValidateThresholdsForKind(contract.KindFingerprintProbe, []contract.Threshold{
			{Metric: metric, Comparison: contract.EQ, Value: "1"},
		})
		if len(problems) != 0 {
			t.Errorf("%s: %v", metric, problems)
		}
	}
	problems := ValidateThresholdsForKind(contract.KindFingerprintProbe, []contract.Threshold{
		{Metric: "noSuchThingConformant", Comparison: contract.EQ, Value: "1"},
	})
	if len(problems) == 0 {
		t.Error("a derived name over an unregistered base was not reported")
	}
}
