// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

// #755: each verified pattern lands in the device log as a UTC-timed bucket,
// so a long retention soak says WHEN flips appeared, not only how many.
func TestRunTestRecordsEachPatternInTheDevlog(t *testing.T) {
	buf := make([]byte, 64)
	never := func() (string, bool) { return "", false }
	res, err := runTest(buf, plan{holdSeconds: 0}, never, &emitter{w: discard{}}, func(string, ...any) {})
	if err != nil {
		t.Fatalf("runTest: %v", err)
	}
	a := res.devlogArtifact()
	if !strings.Contains(a, "-----BEGIN BURNIN ARTIFACT devlog.ndjson application/x-ndjson-----") ||
		!strings.Contains(a, `"bitFlips":[0.000,0.000,0.000]`) {
		t.Errorf("no per-pattern record:\n%s", a)
	}
	if strings.Contains(a, `"kind":"bit_flips"`) {
		t.Error("a clean run logged a bit-flip event")
	}
}
