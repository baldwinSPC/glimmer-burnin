// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestVerdictLabel(t *testing.T) {
	for _, tc := range []struct {
		phase       string
		provisional bool
		want        string
	}{
		{"Passed", true, "Passed (provisional thresholds)"},
		{"Passed", false, "Passed"},
		// A failure is a failure whatever its bars were; the label only ever
		// qualifies a pass.
		{"Failed", true, "Failed"},
		{"Error", true, "Error"},
	} {
		if got := VerdictLabel(tc.phase, tc.provisional); got != tc.want {
			t.Errorf("VerdictLabel(%s, %v) = %q, want %q", tc.phase, tc.provisional, got, tc.want)
		}
	}
	for _, p := range Phases {
		if string(p) == VerdictPassedProvisional {
			t.Fatal("the provisional label must never be a phase")
		}
	}
}

func TestAnyProvisionalThresholds(t *testing.T) {
	measured := TestResult{Name: "a", Applied: []AppliedGate{{Metric: "x", Value: "1"}}}
	predicted := TestResult{Name: "b", Applied: []AppliedGate{{Metric: "y", Value: "1", Provenance: "predicted"}}}
	// A predicted gate that was VIOLATED does not make a pass provisional: it
	// made no pass at all.
	violated := TestResult{Name: "c", Violations: []Violation{{Metric: "z", Provenance: "predicted"}}}
	if AnyProvisionalThresholds([]TestResult{measured, violated}) {
		t.Error("no predicted gate was satisfied, yet the run is provisional")
	}
	if !AnyProvisionalThresholds([]TestResult{measured, predicted}) {
		t.Error("a satisfied predicted gate did not make the run provisional")
	}
}

// Sent when false, like baseline: an absent key is indistinguishable from an
// older producer that never sent it.
func TestProvisionalThresholdsIsSentWhenFalse(t *testing.T) {
	raw, err := json.Marshal(Envelope{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"provisionalThresholds":false`) {
		t.Errorf("provisionalThresholds omitted when false: %s", raw)
	}
}
