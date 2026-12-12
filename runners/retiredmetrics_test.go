// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// retiredMetrics are names no runner here may emit again, with what replaced
// them. Images published before they were retired still print them, which is
// why pkg/contract keeps them registered (as Evidence, described as retired):
// a stored result must keep reading the way it did.
var retiredMetrics = map[string]string{
	// The split-half drift: one difference of two half-means, no interval,
	// and on correlated samples no sense of what is noise. Replaced by
	// `burnin compare --drift` over the telemetry.jsonl artifact, a Theil-Sen
	// slope over window means with its interval and a Holm-corrected test.
	"sm_clock_steady_state_delta_pct": "burnin compare --drift over telemetry.jsonl",
	"smClockSteadyStateDeltaPct":      "burnin compare --drift over telemetry.jsonl",
	"bandwidthSteadyStateDeltaPct":    "burnin compare --drift over fabric-soak's telemetry.jsonl",
}

func TestNoRunnerSourceEmitsARetiredMetric(t *testing.T) {
	sources := map[string]bool{".go": true, ".h": true, ".cuh": true, ".cu": true, ".cc": true, ".cpp": true, ".hip": true}
	checked := 0
	// Read through an os.Root so the walk cannot be led out of runners/.
	root, err := os.OpenRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	fsys := root.FS()
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !sources[filepath.Ext(p)] {
			return err
		}
		// Tests may name a retired metric (this one does, and captured output
		// from older images carries them).
		if strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, "_test.cc") {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		checked++
		for name, instead := range retiredMetrics {
			if strings.Contains(string(b), name) {
				t.Errorf("%s emits the retired %s; use %s", p, name, instead)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 20 {
		t.Fatalf("checked only %d runner sources, which cannot be right", checked)
	}
}
