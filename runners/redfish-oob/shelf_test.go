package main

import (
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/rackpulse"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The shelf's own power, timed, is what a Group pulse run is lined up with
// (#686). The artifact must parse with the operator's own reader, and its
// times must be this pod's sample times.
func TestPowerShelfReadingsAreTimedAndFenced(t *testing.T) {
	m := newMockBMC(t, "public-power-shelf")
	watts := []float64{6000, 9250, 7000, 6500}
	m.mutate = func(path string, nth int, doc map[string]any) {
		if strings.HasSuffix(path, "/PowerShelves/1/Metrics") && nth <= len(watts) {
			doc["PowerWatts"] = map[string]any{"Reading": watts[nth-1]}
		}
	}
	cfg := m.cfg(30*time.Second, 10*time.Second)
	t0 := cfg.now()
	r := runCfg(t, cfg)
	if r.code != exitPass {
		t.Fatalf("exit %d\n%s", r.code, r.out)
	}
	expect(t, r, map[string]string{"powerShelfPowerPeakW": "9250"})

	res := runner.Parse(string(contract.KindRedfishOOB), r.out, r.code)
	var payload string
	for _, a := range res.Artifacts {
		if a.Name == rackpulse.ShelfArtifact && a.Dropped == "" {
			payload = a.Payload
		}
	}
	if payload == "" {
		t.Fatalf("no %s artifact in\n%s", rackpulse.ShelfArtifact, r.out)
	}
	series, err := rackpulse.ParseShelfSeries(payload)
	if err != nil {
		t.Fatalf("the operator cannot read the artifact: %v\n%s", err, payload)
	}
	if len(series) != len(watts) {
		t.Fatalf("%d readings, want one per sample (%d): %+v", len(series), len(watts), series)
	}
	for i, s := range series {
		if s.Watts != watts[i] {
			t.Errorf("reading %d = %v W, want %v", i, s.Watts, watts[i])
		}
		if want := t0.Add(time.Duration(i) * 10 * time.Second).UnixMilli(); s.UnixMs != want {
			t.Errorf("reading %d at %d, want the sample's own time %d", i, s.UnixMs, want)
		}
		if !strings.HasSuffix(s.Shelf, "/redfish/v1/PowerEquipment/PowerShelves/1") || strings.HasPrefix(s.Shelf, "/") {
			t.Errorf("shelf %q does not name the rack manager and the shelf", s.Shelf)
		}
	}
	if _, ok := res.Metrics["powerShelfPowerPeakW"]; !ok {
		t.Errorf("an artifact line leaked into or displaced the metrics: %v", res.Metrics)
	}
}

// A service with no power shelf has nothing to fence and says n/a.
func TestNoPowerShelfIsNAAndNoArtifact(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	r := runCfg(t, m.cfg(30*time.Second, 10*time.Second))
	expect(t, r, map[string]string{"powerShelfPowerPeakW": "n/a"})
	if strings.Contains(r.out, rackpulse.ShelfArtifact) {
		t.Errorf("a shelf artifact from a service with no shelf:\n%s", r.out)
	}
}
