// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package rackpulse

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// A three-node rack that stepped together: onsets within 1.2 ms, a 60 s
// window, the nodes' devices peaking at 9000 W between them.
func rack() map[string]string {
	return map[string]string{
		MetricOnsetSpread: "1.2",
		MetricWindowStart: "1700000000000",
		MetricWindowEnd:   "1700000060000",
		MetricNodePeak:    "9000",
	}
}

func shelfIn(w ...float64) []ShelfSample {
	var out []ShelfSample
	for i, v := range w {
		out = append(out, ShelfSample{UnixMs: 1700000000000 + int64(i+1)*5000, Shelf: "/redfish/v1/PowerEquipment/PowerShelves/1", Watts: v})
	}
	return out
}

func f(v float64) *float64 { return &v }

func TestCorrelate_EvidenceOnlyWithoutAThreshold(t *testing.T) {
	a := Correlate(rack(), shelfIn(6000, 11250, 7000), 1, Thresholds{})
	if a.Status != StatusEvidenceOnly {
		t.Fatalf("status = %q, want evidence-only: %+v", a.Status, a)
	}
	want := map[string]string{
		MetricShelfPeak: "11250", MetricShelfPct: "125", MetricShelfSamples: "3", MetricAlignment: "evidence-only",
	}
	for k, v := range want {
		if a.Metrics[k] != v {
			t.Errorf("%s = %q, want %q", k, a.Metrics[k], v)
		}
	}
	if len(a.Unjudged) != 0 || len(a.Violations) != 0 {
		t.Errorf("unexpected findings: %+v", a)
	}
}

// Readings outside the window describe some other load and must not count.
func TestCorrelate_OnlyReadingsInsideTheWindowCount(t *testing.T) {
	shelf := append(shelfIn(5000), ShelfSample{UnixMs: 1699999990000, Shelf: "s", Watts: 99999},
		ShelfSample{UnixMs: 1700000070000, Shelf: "s", Watts: 88888})
	a := Correlate(rack(), shelf, 1, Thresholds{})
	if a.Metrics[MetricShelfPeak] != "5000" || a.Metrics[MetricShelfSamples] != "1" {
		t.Errorf("shelf figures = %v, want only the one in-window reading", a.Metrics)
	}
}

// Two shelves feed one rack: their peaks add. One shelf read twice by two
// redfish-oob pods does not double.
func TestCorrelate_DistinctShelvesAddTheSameShelfDoesNot(t *testing.T) {
	shelf := []ShelfSample{
		{UnixMs: 1700000005000, Shelf: "A", Watts: 4000},
		{UnixMs: 1700000005100, Shelf: "A", Watts: 4100},
		{UnixMs: 1700000005000, Shelf: "B", Watts: 5000},
	}
	a := Correlate(rack(), shelf, 2, Thresholds{})
	if a.Metrics[MetricShelfPeak] != "9100" {
		t.Errorf("shelf peak = %q, want 4100 + 5000", a.Metrics[MetricShelfPeak])
	}
}

// THE FAIL-CLOSED RULE: no out-of-band data is unjudged, never passed —
// with a threshold configured or without one.
func TestCorrelate_MissingOutOfBandDataIsUnjudgedNeverPassed(t *testing.T) {
	for _, c := range []struct {
		name    string
		shelf   []ShelfSample
		sources int
		reason  string
	}{
		{"no redfish-oob series at all", nil, 0, "no redfish-oob test"},
		{"a series with nothing in the window", []ShelfSample{{UnixMs: 1600000000000, Shelf: "A", Watts: 1}}, 1, "fell inside the pulse window"},
	} {
		for _, th := range []Thresholds{{}, {MaxOnsetSpreadMs: f(5)}, {MinShelfToNodePeakPct: f(50)}} {
			a := Correlate(rack(), c.shelf, c.sources, th)
			if a.Status != StatusUnjudged || a.Metrics[MetricAlignment] != "unjudged" {
				t.Errorf("%s, thresholds %+v: status = %q, want unjudged", c.name, th, a.Status)
			}
			if _, ok := a.Metrics[MetricShelfPeak]; ok {
				t.Errorf("%s: a shelf peak was reported with no in-window reading", c.name)
			}
			found := false
			for _, u := range a.Unjudged {
				found = found || (u.Metric == MetricShelfPeak && strings.Contains(u.Reason, c.reason))
			}
			if !found {
				t.Errorf("%s: no unjudged finding saying %q: %+v", c.name, c.reason, a.Unjudged)
			}
		}
	}
}

func TestCorrelate_MissingOnsetSpreadIsUnjudged(t *testing.T) {
	g := rack()
	delete(g, MetricOnsetSpread)
	a := Correlate(g, shelfIn(9000), 1, Thresholds{MaxOnsetSpreadMs: f(5)})
	if a.Status != StatusUnjudged {
		t.Fatalf("status = %q, want unjudged", a.Status)
	}
	configured := false
	for _, u := range a.Unjudged {
		configured = configured || (u.Index == 0 && u.Metric == MetricOnsetSpread)
	}
	if !configured {
		t.Errorf("the configured spread threshold is not named unjudged: %+v", a.Unjudged)
	}
}

func TestCorrelate_ThresholdsPassAndFail(t *testing.T) {
	a := Correlate(rack(), shelfIn(9500), 1, Thresholds{MaxOnsetSpreadMs: f(5), MinShelfToNodePeakPct: f(80), MaxShelfToNodePeakPct: f(150)})
	if a.Status != StatusPass {
		t.Errorf("status = %q, want pass: %+v", a.Status, a)
	}

	a = Correlate(rack(), shelfIn(3000), 1, Thresholds{MaxOnsetSpreadMs: f(1), MinShelfToNodePeakPct: f(80)})
	if a.Status != StatusFail {
		t.Fatalf("status = %q, want fail: %+v", a.Status, a)
	}
	if len(a.Violations) != 2 || a.Violations[0].Index != 0 || a.Violations[1].Index != 1 {
		t.Errorf("violations = %+v, want the spread (index 0) and the shelf minimum (index 1)", a.Violations)
	}
}

// A measured figure outside its bar is a finding even when another figure is
// missing: fail outranks unjudged.
func TestCorrelate_AViolationOutranksAMissingFigure(t *testing.T) {
	a := Correlate(rack(), nil, 0, Thresholds{MaxOnsetSpreadMs: f(0.5)})
	if a.Status != StatusFail {
		t.Errorf("status = %q, want fail", a.Status)
	}
}

func TestParseThresholds(t *testing.T) {
	th, err := ParseThresholds(`{"maxOnsetSpreadMs":5,"minShelfToNodePeakPct":80}`)
	if err != nil || *th.MaxOnsetSpreadMs != 5 || *th.MinShelfToNodePeakPct != 80 || th.MaxShelfToNodePeakPct != nil {
		t.Fatalf("parse = %+v, %v", th, err)
	}
	for _, bad := range []string{
		`{}`, `{"maxOnsetSpreadMS":5}`, `{"maxOnsetSpreadMs":-1}`, `not json`,
		`{"minShelfToNodePeakPct":90,"maxShelfToNodePeakPct":80}`, `{"maxOnsetSpreadMs":5}{"x":1}`,
	} {
		if _, err := ParseThresholds(bad); err == nil {
			t.Errorf("ParseThresholds(%s) accepted", bad)
		}
	}
}

func TestShelfSeriesRoundTripsAndRefusesHoles(t *testing.T) {
	in := shelfIn(1, 2.5)
	got, err := ParseShelfSeries(FormatShelfSeries(in))
	if err != nil || len(got) != 2 || got[1] != in[1] {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	for _, bad := range []string{
		"{\"t\":1,\"shelf\":\"A\",\"w\":1}\nnot json\n",
		"{\"t\":0,\"shelf\":\"A\",\"w\":1}\n",
		"{\"t\":1,\"shelf\":\"\",\"w\":1}\n",
		"{\"t\":1,\"shelf\":\"A\",\"w\":-1}\n",
		"{\"t\":1,\"shelf\":\"A\",\"w\":1,\"x\":2}\n",
	} {
		if _, err := ParseShelfSeries(bad); err == nil {
			t.Errorf("ParseShelfSeries(%q) accepted", bad)
		}
	}
}

// Every figure this package sets is a registered evidence metric, so a
// profile cannot mistake one for a hardware gate.
func TestFiguresAreRegisteredEvidence(t *testing.T) {
	for _, name := range []string{MetricOnsetSpread, MetricWindowStart, MetricWindowEnd, MetricNodePeak,
		MetricShelfPeak, MetricShelfPct, MetricShelfSamples, MetricAlignment} {
		m, ok := contract.Lookup(name)
		if !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		if m.ThresholdUse != contract.ThresholdUseEvidence {
			t.Errorf("%s is %q, want evidence until a rack has been measured", name, m.ThresholdUse)
		}
	}
}
