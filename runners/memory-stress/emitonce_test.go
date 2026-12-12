// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

// Every metric of the final block is printed once. The EDAC block was emitted
// twice — harmless to a last-occurrence-wins parser, but the second read of the
// counters is a later measurement than the run it claims to describe, and a
// duplicated block is how two different readings of one key land in one log.
func TestEachMetricIsEmittedOnce(t *testing.T) {
	code, reason, stdout, stderr := runExecute(t, cleanRun, 0, nil)
	if code != exitPass {
		t.Fatalf("exit = %d (%s)\nstderr:\n%s", code, reason, stderr)
	}
	seen := map[string]int{}
	for _, line := range strings.Split(stdout, "\n") {
		key, _, ok := strings.Cut(line, "=")
		if !ok || key == "" || strings.ContainsAny(key, " \t") {
			continue
		}
		seen[key]++
	}
	if seen["edac_ce_delta"] == 0 {
		t.Fatalf("edac_ce_delta was not emitted at all:\n%s", stdout)
	}
	for k, n := range seen {
		if n > 1 {
			t.Errorf("%s emitted %d times:\n%s", k, n, stdout)
		}
	}
}
