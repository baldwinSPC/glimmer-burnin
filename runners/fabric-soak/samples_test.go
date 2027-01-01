// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// emittedNames runs what the CLIENT prints at the end of a completed soak —
// emit(), emitServerCounters(), reportServerFabric() and its own FabricReport()
// — with every optional metric present, and returns the metric names.
//
// The client alone, on purpose: off-cluster `burnin run` judges the client's
// result with no pair merge, so a gated name only the server prints is "not
// reported" on every bare-metal pair even though a cluster would pass it.
func emittedNames(t *testing.T) map[string]bool {
	t.Helper()
	var s soak
	for i := 0; i < 8; i++ {
		s.record(90+float64(i), true)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	full := counterReport{rails: railCounters{"mlx5_0/1": {"link_downed": 0}}, clean: true, read: true,
		complete: true, readCount: len(countersOfInterest)}
	emit(&s, nil, &full, false)
	emitServerCounters(full)
	// The shared fabric reader (#948) prints its own names: one exercised port
	// whose error counter was read at both ends, as each end of the Pair.
	port := func(v uint64) *FabricPortReading {
		return &FabricPortReading{Key: "mlx5_0/1", Counters: map[string]uint64{"counters/symbol_error": v},
			Sources: map[string]bool{fabricSrcCounters: true}}
	}
	d := DiffFabric(FabricReading{Ports: map[string]*FabricPortReading{"mlx5_0/1": port(0)}},
		FabricReading{Ports: map[string]*FabricPortReading{"mlx5_0/1": port(0)}})
	quiet := func(string, ...any) {}
	span := &serverFabric{Before: FabricReading{Ports: map[string]*FabricPortReading{"mlx5_0/1": port(0)}},
		After: FabricReading{Ports: map[string]*FabricPortReading{"mlx5_0/1": port(0)}}}
	if why := reportServerFabric(span, metric, quiet); why != "" {
		t.Fatalf("fixture server span is broken: %s", why)
	}
	if why := FabricReport(d, false, metric, quiet); why != "" {
		t.Fatalf("fixture delta is broken: %s", why)
	}
	os.Stdout = stdout
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for name := range runner.Parse("fabric-soak", string(out), 0).Metrics {
		names[name] = true
	}
	return names
}

// TestSamplesGateFabricSoakOnMetricsItEmits is #714 for this runner. A
// threshold on a name the runner never prints is reported as "not reported" on
// every node, which reads as a hardware verdict. The extended profile gated
// `bandwidthGbps`, which is registered (for ib-write-bw) but is not something
// fabric-soak emits.
//
// Scoped to fabric-soak: the metric registry is global, not per kind, so a
// generic "every sample threshold names a metric its kind emits" check needs a
// per-kind emitted-metric table that does not exist yet.
func TestSamplesGateFabricSoakOnMetricsItEmits(t *testing.T) {
	emitted := emittedNames(t)
	if !emitted["minBandwidthGbps"] || !emitted["linkErrorEvents"] {
		t.Fatalf("emit() no longer prints the names the samples rely on: %v", emitted)
	}

	files, err := filepath.Glob(filepath.Join("..", "..", "config", "samples", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no samples found: %v", err)
	}
	kindRe := regexp.MustCompile(`(?m)^\s+kind:\s*fabric-soak\s*$`)
	metricRe := regexp.MustCompile(`(?m)^\s*-\s*metric:\s*(\S+)`)
	checked := 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range strings.Split(string(raw), "\n---") {
			if !kindRe.MatchString(doc) {
				continue
			}
			for _, m := range metricRe.FindAllStringSubmatch(doc, -1) {
				checked++
				if !emitted[m[1]] {
					t.Errorf("%s gates a fabric-soak test on %q, which the runner never emits", filepath.Base(file), m[1])
				}
			}
		}
	}
	if checked == 0 {
		t.Error("found no fabric-soak threshold in any sample; this guard is checking nothing")
	}
}
