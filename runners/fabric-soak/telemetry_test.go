// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The per-window series is the GPU soak family's telemetry.jsonl artifact, so
// it must survive the same two readers: pkg/runner's fence extraction (which
// keeps it out of the metrics) and compare.TelemetrySeries (which fits the
// drift over it). Test-only imports, as in metricnames_test.go.

func warmingSoak(n int) *soak {
	var s soak
	for i := 0; i < n; i++ {
		// A link that loses 0.05 Gb/s a window as it warms, with a
		// failed window in the middle.
		s.recordAt(float64(20*(i+1)), 97.5-0.05*float64(i), i != n/2)
	}
	return &s
}

func TestTheTelemetryArtifactIsLiftedOutAndKeptWhole(t *testing.T) {
	s := warmingSoak(40)
	out := "soakIterations=40\nsoakFailedIterations=1\n" + s.telemetry(20, telemetryBudgetBytes)
	res := runner.Parse("fabric-soak", out, 1)

	if len(res.Metrics) != 2 {
		t.Errorf("the artifact leaked into the metrics: %v", res.Metrics)
	}
	if len(res.Artifacts) != 1 {
		t.Fatalf("got %d artifacts, want 1", len(res.Artifacts))
	}
	a := res.Artifacts[0]
	if a.Name != "telemetry.jsonl" || a.MediaType != "application/x-ndjson" || a.Dropped != "" {
		t.Fatalf("artifact %q %q dropped %q", a.Name, a.MediaType, a.Dropped)
	}
	// Header plus the 39 completed windows; the failed one is counted, not
	// written as a zero.
	if n := strings.Count(a.Payload, "\n"); n != 40 {
		t.Errorf("%d lines, want 40", n)
	}
	if !strings.Contains(a.Payload, `"windows": 40, "failedWindows": 1`) {
		t.Errorf("the header does not count the failed window:\n%s", a.Payload[:200])
	}
	if strings.Contains(a.Payload, `"bandwidthGbps": 0.00`) {
		t.Error("a failed window was written as a zero")
	}
}

func TestCompareReadsAWarmingLinkAsFalling(t *testing.T) {
	s := warmingSoak(200)
	series, err := compare.TelemetrySeries("fabric", strings.NewReader(s.telemetry(20, telemetryBudgetBytes)))
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 1 || series[0].Key != "fabric/bandwidthGbps[device=0]" {
		t.Fatalf("series %+v", series)
	}
	if got := len(series[0].Values); got != compare.DriftWindows {
		t.Fatalf("%d window means, want %d", got, compare.DriftWindows)
	}
	rs := compare.Drift(series, compare.Options{DefaultTolerance: 0.01, Alpha: 0.05})
	if rs[0].Outcome != compare.Drifting || !strings.Contains(rs[0].Cause, "falling, the worse direction") {
		t.Errorf("a warming link read as %s (%s)", rs[0].Outcome, rs[0].Cause)
	}
}

func TestALongSoakIsThinnedWithinTheBudget(t *testing.T) {
	// A week of 20 s windows is 30240 points, several times the budget.
	var s soak
	for i := 0; i < 30240; i++ {
		s.recordAt(float64(20*(i+1)), 97.5, true)
	}
	out := s.telemetry(20, telemetryBudgetBytes)
	if len(out) > telemetryBudgetBytes || len(out) > runner.MaxArtifactBytes {
		t.Fatalf("%d bytes, over the budget", len(out))
	}
	if _, err := compare.TelemetrySeries("week", strings.NewReader(out)); err != nil {
		t.Fatal(err)
	}
	// The last point is still near the end of the soak, not only its start.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-2]; !strings.Contains(last, `"t": 6046`) {
		t.Errorf("the thinned record stops early: %s", last)
	}
}

func TestNoCompletedWindowRendersNoArtifact(t *testing.T) {
	var s soak
	s.recordAt(20, 0, false)
	if out := s.telemetry(20, telemetryBudgetBytes); out != "" {
		t.Errorf("an empty series was rendered: %q", out)
	}
}
