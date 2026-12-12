// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"strings"
)

// telemetryBudgetBytes bounds the rendered artifact. pkg/runner refuses one
// over 256 KiB, and a refusal would lose the whole series; the GPU soak family
// renders within the same 200 KiB.
const telemetryBudgetBytes = 200 * 1024

// telemetryLineBytes is a generous upper bound on one rendered point.
const telemetryLineBytes = 128

// telemetry renders the completed windows as the telemetry.jsonl artifact, in
// the format the GPU soak runners emit (runners/thermal-soak/soak_series.h
// renderArtifact): a header line, then one JSON object per point with device,
// t and warmup, carrying bandwidthGbps where theirs carry smMHz. burnin compare
// --drift reads it and fits a Theil-Sen slope over window means, which is the
// within-soak drift test the split-half bandwidth delta this runner used to
// print only approximated.
//
// Only completed windows are points. A failed window has no bandwidth, and a
// zero would be a measurement nobody made; the header counts them instead. A
// link has no warm-up the runner excludes, so every point says warmup false.
// When there are more windows than the budget allows, they are thinned evenly
// and the header says so, exactly as the GPU form does, so a reader never
// mistakes a sparse record for a sparse soak.
//
// Empty when no window completed: there is no series to report.
func (s *soak) telemetry(windowSeconds, budgetBytes int) string {
	var done []window
	for _, w := range s.windows {
		if w.ok {
			done = append(done, w)
		}
	}
	if len(done) == 0 {
		return ""
	}
	maxLines := budgetBytes / telemetryLineBytes
	if maxLines < 2 {
		maxLines = 2
	}
	perDev := maxLines - 1
	step := 1
	if len(done) > perDev {
		step = (len(done) + perDev - 1) / perDev
	}

	var b strings.Builder
	b.WriteString("-----BEGIN BURNIN ARTIFACT telemetry.jsonl application/x-ndjson-----\n")
	fmt.Fprintf(&b, "{\"sampleIntervalS\": %.3f, \"devices\": 1, \"linesPerDeviceMax\": %d, "+
		"\"windows\": %d, \"failedWindows\": %d}\n",
		float64(windowSeconds), perDev, len(s.windows), len(s.windows)-len(done))
	for i := 0; i < len(done); i += step {
		fmt.Fprintf(&b, "{\"device\": 0, \"t\": %.2f, \"warmup\": false, \"bandwidthGbps\": %.2f}\n",
			done[i].t, done[i].gbps)
	}
	b.WriteString("-----END BURNIN ARTIFACT-----\n")
	return b.String()
}
