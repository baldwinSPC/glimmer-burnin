// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"regexp"
	"testing"
)

// measuredPrintf is a printf whose format opens with `<key>=%`: one emission of
// a measured value. A key's `n/a` alternative is a different literal and is not
// counted, so "measured here, declared unmeasurable there" stays legal.
var measuredPrintf = regexp.MustCompile(`printf\("([a-zA-Z][A-Za-z0-9_]*)=%`)

// cpu-bench printed its AVX-512 pair and its whole per-NUMA-node FMA block
// twice: a copy-paste that ran every one of those phases a second time, past the
// window splitWindows had budgeted for them, and printed each metric twice. The
// parser keeps the last value, so the second run silently replaced the first.
// Each measured metric has exactly one printf in the source.
func TestCPUBenchEmitsEachMeasuredMetricOnce(t *testing.T) {
	raw, err := os.ReadFile("cpu-bench/cpu_bench.cc")
	if err != nil {
		t.Fatal(err)
	}
	src := blockComment.ReplaceAllString(lineComment.ReplaceAllString(string(raw), ""), "")
	seen := map[string]int{}
	for _, m := range measuredPrintf.FindAllStringSubmatch(src, -1) {
		seen[m[1]]++
	}
	if seen["fmaAllCoreGflops"] != 1 {
		t.Fatalf("fmaAllCoreGflops printed %d times; the scan is not reading the source it guards", seen["fmaAllCoreGflops"])
	}
	for k, n := range seen {
		if n > 1 {
			t.Errorf("cpu_bench.cc prints %s from %d places; a measured metric is emitted once", k, n)
		}
	}
}
