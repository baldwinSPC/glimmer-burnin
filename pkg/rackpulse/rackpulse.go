// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package rackpulse lines a Group-scope power-swing pulse run up against the
// power shelf's own out-of-band readings and reports how well the rack stepped
// together (#686).
//
// # What each side knows
//
// Every rank of a Group pulse run reports when its step train began against the
// start the barrier gave it (pulseOnsetLagMs), the wall-clock window its steps
// covered (pulseWindowStartUnixMs, pulseWindowEndUnixMs) and the peak its own
// devices drew (pulsePowerPeakW). pkg/group folds those into the rack's figures:
// the spread of the onsets, the union of the windows, and the sum of the peaks.
//
// The redfish-oob kind polls the rack manager, and with it each power shelf's
// PowerDistributionMetrics.PowerWatts, every few seconds, and returns the timed
// readings as an artifact (ShelfArtifact). Nothing on a node can see the shelf,
// and nothing at the shelf can see a node's devices; this package is where the
// two meet.
//
// # The figures
//
//   - pulseOnsetSpreadMs (from pkg/group): how far apart the ranks began.
//   - rackPulseShelfPeakW: the shelf's highest reading inside the window.
//   - rackPulseShelfToNodePeakPct: that peak against the nodes' summed peaks.
//
// Redfish is polled at seconds and a pulse is milliseconds, so the shelf figure
// says whether the shelf saw the train's load at all and roughly how much of
// it, never the shape of an edge.
//
// # Evidence until somebody measures a rack
//
// Nobody has run this on a rack, so no healthy range is known and the default
// is EVIDENCE: the figures are reported and decide nothing. A site with a
// number sets it in the BurnInRun annotation AlignmentAnnotationName. A figure that
// could not be computed — above all, no shelf reading inside the window —
// leaves the alignment UNJUDGED, and once any threshold is configured the
// result is then an Error. It is never a pass: a rack the shelf did not watch
// has not been shown to step together.
package rackpulse

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// AlignmentAnnotationName is the name part of the BurnInRun annotation carrying
// the thresholds. The operator builds the full key under the configured label
// domain (identity.Key), so with the default domain it is
// burnin.glimmer.ai/<name>. This package stays Kubernetes-free, so it names the
// annotation by this part alone.
const AlignmentAnnotationName = "rack-pulse-alignment"

// ShelfArtifact is the artifact name redfish-oob returns its timed shelf
// readings under.
const ShelfArtifact = "power-shelf.jsonl"

// The metrics this package sets on a Group pulse result.
const (
	MetricOnsetSpread  = "pulseOnsetSpreadMs"
	MetricWindowStart  = "pulseWindowStartUnixMs"
	MetricWindowEnd    = "pulseWindowEndUnixMs"
	MetricNodePeak     = "pulsePowerPeakW"
	MetricShelfPeak    = "rackPulseShelfPeakW"
	MetricShelfPct     = "rackPulseShelfToNodePeakPct"
	MetricShelfSamples = "rackPulseShelfSamples"
	MetricAlignment    = "rackPulseAlignment"
)

// Status is the reading rackPulseAlignment carries.
type Status string

const (
	// StatusEvidenceOnly: every figure was computed and no threshold is set.
	StatusEvidenceOnly Status = "evidence-only"
	// StatusPass: every configured threshold was met.
	StatusPass Status = "pass"
	// StatusFail: a configured threshold was not met.
	StatusFail Status = "fail"
	// StatusUnjudged: a figure could not be computed. With any threshold
	// configured the result is an Error; without one it is still never "pass".
	StatusUnjudged Status = "unjudged"
)

// Thresholds is the annotation's content. Every field is optional; at least one
// must be set. Index is each field's position in this list, which is what a
// Violation's Index names.
type Thresholds struct {
	MaxOnsetSpreadMs      *float64 `json:"maxOnsetSpreadMs,omitempty"`
	MinShelfToNodePeakPct *float64 `json:"minShelfToNodePeakPct,omitempty"`
	MaxShelfToNodePeakPct *float64 `json:"maxShelfToNodePeakPct,omitempty"`
}

// Configured reports whether any threshold is set.
func (t Thresholds) Configured() bool {
	return t.MaxOnsetSpreadMs != nil || t.MinShelfToNodePeakPct != nil || t.MaxShelfToNodePeakPct != nil
}

// ParseThresholds reads the annotation strictly. An unknown field is refused:
// a misspelt bar would otherwise read as no bar, and the figure it was meant
// to gate would quietly stay evidence.
func ParseThresholds(raw string) (Thresholds, error) {
	var t Thresholds
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return t, fmt.Errorf("annotation %s is not a valid rack alignment threshold (want e.g. "+
			`{"maxOnsetSpreadMs":5,"minShelfToNodePeakPct":80}): %v`, AlignmentAnnotationName, err)
	}
	if dec.More() {
		return t, fmt.Errorf("annotation %s holds more than one JSON value", AlignmentAnnotationName)
	}
	// encoding/json matches field names case-insensitively, so a key spelt
	// "maxOnsetSpreadMS" would be taken. Spelling is part of the contract here.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return t, fmt.Errorf("annotation %s: %v", AlignmentAnnotationName, err)
	}
	for k := range keys {
		switch k {
		case "maxOnsetSpreadMs", "minShelfToNodePeakPct", "maxShelfToNodePeakPct":
		default:
			return t, fmt.Errorf("annotation %s: unknown field %q (want maxOnsetSpreadMs, minShelfToNodePeakPct or "+
				"maxShelfToNodePeakPct)", AlignmentAnnotationName, k)
		}
	}
	if !t.Configured() {
		return t, fmt.Errorf("annotation %s sets no threshold; remove it to keep the figures evidence-only", AlignmentAnnotationName)
	}
	for name, v := range map[string]*float64{
		"maxOnsetSpreadMs": t.MaxOnsetSpreadMs, "minShelfToNodePeakPct": t.MinShelfToNodePeakPct,
		"maxShelfToNodePeakPct": t.MaxShelfToNodePeakPct,
	} {
		if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0) {
			return t, fmt.Errorf("annotation %s: %s=%v must be a finite, non-negative number", AlignmentAnnotationName, name, *v)
		}
	}
	if t.MinShelfToNodePeakPct != nil && t.MaxShelfToNodePeakPct != nil && *t.MinShelfToNodePeakPct > *t.MaxShelfToNodePeakPct {
		return t, fmt.Errorf("annotation %s: minShelfToNodePeakPct %v is above maxShelfToNodePeakPct %v",
			AlignmentAnnotationName, *t.MinShelfToNodePeakPct, *t.MaxShelfToNodePeakPct)
	}
	return t, nil
}

// ShelfSample is one shelf reading: the poll's time on the redfish-oob pod's
// wall clock, the shelf's Redfish identity, and its PowerWatts reading.
type ShelfSample struct {
	UnixMs int64   `json:"t"`
	Shelf  string  `json:"shelf"`
	Watts  float64 `json:"w"`
}

// MaxShelfLines bounds what ParseShelfSeries reads, well past what a runner
// writes, so a corrupt artifact cannot cost the operator unbounded memory.
const MaxShelfLines = 20000

// ParseShelfSeries reads a ShelfArtifact payload: one JSON object per line. A
// line that does not parse is refused whole rather than skipped, because a
// series with a hole in it is a peak that may be missing.
func ParseShelfSeries(payload string) ([]ShelfSample, error) {
	var out []ShelfSample
	sc := bufio.NewScanner(strings.NewReader(payload))
	sc.Buffer(make([]byte, 0, 4096), 64*1024)
	n := 0
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		n++
		if n > MaxShelfLines {
			return nil, fmt.Errorf("%s has more than %d lines", ShelfArtifact, MaxShelfLines)
		}
		var s ShelfSample
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s); err != nil {
			return nil, fmt.Errorf("%s line %d: %v", ShelfArtifact, n, err)
		}
		if s.UnixMs <= 0 || s.Shelf == "" || math.IsNaN(s.Watts) || math.IsInf(s.Watts, 0) || s.Watts < 0 {
			return nil, fmt.Errorf("%s line %d: want a positive time, a shelf and a finite, non-negative reading", ShelfArtifact, n)
		}
		out = append(out, s)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %v", ShelfArtifact, err)
	}
	return out, nil
}

// FormatShelfSeries is ParseShelfSeries' inverse, for the runner and tests.
func FormatShelfSeries(samples []ShelfSample) string {
	var b strings.Builder
	for _, s := range samples {
		line, _ := json.Marshal(s)
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// Finding is one figure or threshold and what became of it.
type Finding struct {
	// Index is the threshold's position in Thresholds, or -1 for a figure
	// with no threshold on it.
	Index  int
	Metric string
	Reason string
}

// Alignment is what Correlate concluded.
type Alignment struct {
	Status Status
	// Metrics are the figures to set on the Group result, rackPulseAlignment
	// included.
	Metrics map[string]string
	// Unjudged are the figures that could not be computed, each with why.
	// A configured threshold whose figure is missing appears here with its
	// Index.
	Unjudged []Finding
	// Violations are the configured thresholds the figures did not meet.
	Violations []Finding
}

// Correlate computes the rack figures from the Group result's metrics and the
// run's shelf readings. shelfSources says how many redfish-oob results offered
// a shelf series at all, so "no out-of-band data" and "out-of-band data, none
// of it inside the window" can be told apart in the reason.
func Correlate(group map[string]string, shelf []ShelfSample, shelfSources int, th Thresholds) Alignment {
	a := Alignment{Metrics: map[string]string{}}
	num := func(k string) (float64, bool) {
		v, ok := group[k]
		if !ok {
			return 0, false
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	unjudged := func(metric, reason string) {
		a.Unjudged = append(a.Unjudged, Finding{Index: -1, Metric: metric, Reason: reason})
	}

	spread, haveSpread := num(MetricOnsetSpread)
	if !haveSpread {
		unjudged(MetricOnsetSpread, "not every rank reported when its step train began (pulseOnsetLagMs), so the onsets have no spread")
	}

	start, haveStart := num(MetricWindowStart)
	end, haveEnd := num(MetricWindowEnd)
	haveWindow := haveStart && haveEnd && end > start
	var shelfPeak float64
	samples := 0
	switch {
	case !haveWindow:
		unjudged(MetricShelfPeak, "the ranks reported no pulse window (pulseWindowStartUnixMs/pulseWindowEndUnixMs) to match shelf readings to")
	case shelfSources == 0:
		unjudged(MetricShelfPeak, "no redfish-oob test in this run returned power-shelf readings ("+ShelfArtifact+"), so nothing out-of-band watched the step")
	default:
		peaks := map[string]float64{}
		for _, s := range shelf {
			t := float64(s.UnixMs)
			if t < start || t > end {
				continue
			}
			samples++
			if w, ok := peaks[s.Shelf]; !ok || s.Watts > w {
				peaks[s.Shelf] = s.Watts
			}
		}
		a.Metrics[MetricShelfSamples] = strconv.Itoa(samples)
		if samples == 0 {
			unjudged(MetricShelfPeak, fmt.Sprintf("none of %d power-shelf reading(s) fell inside the pulse window "+
				"(%s to %s); poll the shelf more often than the window is long, and run redfish-oob alongside the step",
				len(shelf), unixMs(start), unixMs(end)))
			break
		}
		// Summed in a fixed order so the figure does not depend on map order.
		names := make([]string, 0, len(peaks))
		for n := range peaks {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			shelfPeak += peaks[n]
		}
		a.Metrics[MetricShelfPeak] = format(shelfPeak)
	}

	pct, havePct := 0.0, false
	nodePeak, haveNodePeak := num(MetricNodePeak)
	switch {
	case samples == 0:
		unjudged(MetricShelfPct, "there is no shelf peak to compare")
	case !haveNodePeak || nodePeak <= 0:
		unjudged(MetricShelfPct, "not every rank reported its devices' peak (pulsePowerPeakW), so there is no node sum to compare the shelf with")
	default:
		pct = 100 * shelfPeak / nodePeak
		havePct = true
		a.Metrics[MetricShelfPct] = format(pct)
	}

	if th.Configured() {
		check := func(index int, bar *float64, metric string, have bool, v float64, over bool) {
			if bar == nil {
				return
			}
			if !have {
				a.Unjudged = append(a.Unjudged, Finding{Index: index, Metric: metric,
					Reason: fmt.Sprintf("%s could not be computed, so its threshold (%s) is unjudged, never passed", metric, AlignmentAnnotationName)})
				return
			}
			if (over && v > *bar) || (!over && v < *bar) {
				cmp := "above the maximum"
				if !over {
					cmp = "below the minimum"
				}
				a.Violations = append(a.Violations, Finding{Index: index, Metric: metric,
					Reason: fmt.Sprintf("%s %s is %s of %s set in %s", metric, format(v), cmp, format(*bar), AlignmentAnnotationName)})
			}
		}
		check(0, th.MaxOnsetSpreadMs, MetricOnsetSpread, haveSpread, spread, true)
		check(1, th.MinShelfToNodePeakPct, MetricShelfPct, havePct, pct, false)
		check(2, th.MaxShelfToNodePeakPct, MetricShelfPct, havePct, pct, true)
	}

	switch {
	case len(a.Violations) > 0:
		// A figure measured outside a configured bar is a finding about the
		// rack whatever else could not be computed.
		a.Status = StatusFail
	case len(a.Unjudged) > 0:
		// Any figure missing leaves the alignment unjudged, even when the
		// threshold that is set is on a figure that was computed: the
		// alignment is the whole set, and a rack whose shelf nobody watched
		// has not been shown to step together.
		a.Status = StatusUnjudged
	case th.Configured():
		a.Status = StatusPass
	default:
		a.Status = StatusEvidenceOnly
	}
	a.Metrics[MetricAlignment] = string(a.Status)
	return a
}

func format(f float64) string {
	return strconv.FormatFloat(math.Round(f*1000)/1000, 'f', -1, 64)
}

func unixMs(f float64) string { return strconv.FormatInt(int64(f), 10) }
