// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"go/parser"
	"go/token"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

func TestKernelIsDeterministicAndSeedDependent(t *testing.T) {
	first, again := kernel(seedFor(0)), kernel(seedFor(0))
	if first != again {
		t.Fatal("the same seed gave two answers; a correct core could never match its reference")
	}
	if kernel(seedFor(0)) == kernel(seedFor(1)) {
		t.Fatal("two workers compute the same answer; a single bad cache line could satisfy both")
	}
}

func TestFloorPct(t *testing.T) {
	if _, ok := floorPct([]uint64{100}); ok {
		t.Error("a floor over one window is the best window, so it must not be reported")
	}
	if _, ok := floorPct([]uint64{0, 0}); ok {
		t.Error("a floor over windows that did nothing must not be reported")
	}
	if got, ok := floorPct([]uint64{100, 80, 90}); !ok || got != 80 {
		t.Errorf("floor = %v (%v), want 80", got, ok)
	}
}

func TestSoakTimesCompleteWindowsAndCountsWork(t *testing.T) {
	r := soak(2, 350*time.Millisecond, 100*time.Millisecond, kernel)
	if len(r.windows) != 3 {
		t.Errorf("windows = %d, want 3 complete windows in 350ms at 100ms (the partial one is not timed)", len(r.windows))
	}
	if r.iterations == 0 || r.miscompares != 0 {
		t.Errorf("iterations=%d miscompares=%d, want work and no miscompares from a correct kernel", r.iterations, r.miscompares)
	}
}

// A core that lies once warm: the reference is computed first, then the kernel
// starts returning a wrong answer. Every such iteration is a miscompare.
func TestSoakCatchesACoreThatGoesWrong(t *testing.T) {
	// soak computes one reference per worker before timing anything, so every
	// call after those two lies, however few iterations a slow (race-enabled)
	// CI runner fits into the window.
	var calls atomic.Int64
	liar := func(seed uint64) uint64 {
		if calls.Add(1) > 2 {
			return kernel(seed) ^ 1
		}
		return kernel(seed)
	}
	r := soak(2, 200*time.Millisecond, 100*time.Millisecond, liar)
	if r.miscompares == 0 {
		t.Fatal("a kernel returning wrong answers produced no miscompares")
	}
	if r.firstBadWorker < 0 {
		t.Error("the worker that first went wrong was not recorded")
	}
}

func TestEmittedMetricNamesObeyTheContract(t *testing.T) {
	emitted := []string{
		"cpuSoakWorkers=20",
		"elapsedS=600.0",
		"miscompares=0",
		"cpuSoakWindows=60",
		"cpuSoakThroughputFloorPct=97.40",
		"CPU_SOAK_PASS",
	}
	res := runner.Parse("cpu-soak", strings.Join(emitted, "\n"), 0)
	if len(res.Metrics) != len(emitted)-1 {
		t.Fatalf("parsed %d metrics from %d lines: %v", len(res.Metrics), len(emitted)-1, res.Metrics)
	}
	for name := range res.Metrics {
		if _, known := contract.Lookup(name); !known {
			t.Errorf("%q is not in the metric registry", name)
		}
	}
	if res.Verdict != runner.VerdictPass {
		t.Errorf("verdict = %v", res.Verdict)
	}
}

// stress-ng is GPL; this runner must stay standard-library-only.
func TestTheRunnerImportsNothingOutsideTheStandardLibrary(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(strings.Split(path, "/")[0], ".") {
				t.Errorf("%s imports %q; this runner must stay standard-library-only", name, path)
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no non-test .go files to check")
	}
}
