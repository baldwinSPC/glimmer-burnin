package runner

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// clockprobeGB10Telemetry is real stdout: clockprobe with the #547 series,
// 60 s on spark-85a9 (GB10), 2026-09-28. Steady at 83% of rated boost.
//
//go:embed testdata/clockprobe-gb10-telemetry.txt
var clockprobeGB10Telemetry string

func TestParse_ClockprobeEmitsItsSeriesAndDrift(t *testing.T) {
	got := Parse("clockprobe", clockprobeGB10Telemetry, 0)
	if got.Verdict != VerdictPass {
		t.Fatalf("verdict %q (%q)", got.Verdict, got.Message)
	}
	if d := got.Metrics["smClockSteadyStateDeltaPct"]; d != "-0.02" {
		t.Errorf("smClockSteadyStateDeltaPct = %q, want -0.02 (a steady clock)", d)
	}
	var found bool
	for _, a := range got.Artifacts {
		if a.Name == "telemetry.jsonl" && a.Dropped == "" {
			found = true
			// header + samples_taken
			if n := strings.Count(a.Payload, "\n"); n != 496 {
				t.Errorf("%d lines, want 496", n)
			}
			if strings.Contains(a.Payload, `"warmup": true`) {
				t.Error("clockprobe samples only after warm-up, yet the series marks warm-up points")
			}
		}
	}
	if !found {
		t.Fatalf("telemetry.jsonl not extracted: %+v", got.Artifacts)
	}
}

// #655: the catalog ratios are ordinary metrics, and "n/a" is the runner's
// declaration that it looked and the catalog has nothing for this part — which
// must reach Unmeasurable, not Metrics, so a RequiredIfMeasurable gate relaxes
// while an omitted one still fails closed.
func TestParse_ClockprobeCatalogRatios(t *testing.T) {
	out := "sustained_clock_pct=99.00\n" +
		"power_limit_catalog_pct=50.00\n" +
		"sm_clock_catalog_pct=n/a\n"
	got := Parse("clockprobe", out, 1)
	if v := got.Metrics["powerLimitCatalogPct"]; v != "50.00" {
		t.Errorf("powerLimitCatalogPct = %q, want 50.00", v)
	}
	if !got.IsUnmeasurable("smClockCatalogPct") {
		t.Errorf("smClockCatalogPct=n/a was not declared unmeasurable: %+v", got.Unmeasurable)
	}
	if _, ok := got.Metrics["memClockCatalogPct"]; ok {
		t.Error("an omitted ratio appeared as a metric")
	}
	for _, name := range []string{"powerLimitCatalogPct", "smClockCatalogPct", "memClockCatalogPct", "smAppClockDefaultPct", "memAppClockDefaultPct"} {
		if _, ok := contract.Lookup(name); !ok {
			t.Errorf("%s is not registered in pkg/contract", name)
		}
	}
}
