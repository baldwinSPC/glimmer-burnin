// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func result(name, phase string, applied int, nodes ...string) contract.TestResult {
	r := contract.TestResult{Name: name, Kind: "ComputeSmoke", Scope: "Node", Phase: phase, Nodes: nodes}
	for i := 0; i < applied; i++ {
		r.Applied = append(r.Applied, contract.AppliedGate{Index: int32(i), Metric: "m", Comparison: ">=", Value: "1"})
	}
	return r
}

func env(phase string, rs ...contract.TestResult) *contract.Envelope {
	return &contract.Envelope{
		Version: contract.Version, DeliveryID: "d-" + phase, Reason: contract.ReasonPhaseChanged,
		SentAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Run:    contract.RunRef{Namespace: "burnin", Name: "r", UID: "uid-1"},
		Phase:  phase, Results: rs,
	}
}

func outcomes(t *testing.T, e *contract.Envelope) map[string]Outcome {
	t.Helper()
	vs, err := Decide(e)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	m := map[string]Outcome{}
	for _, v := range vs {
		m[v.Node] = v.Outcome
	}
	return m
}

func TestOnlyAGatedPassPromotes(t *testing.T) {
	cases := []struct {
		name string
		e    *contract.Envelope
		want Outcome
	}{
		{"gated pass", env("Passed", result("a", "Passed", 2, "n1")), OutcomePassed},
		{"passed but no gate applied", env("Passed", result("a", "Passed", 0, "n1")), OutcomeInconclusive},
		{"baseline pass", func() *contract.Envelope {
			e := env("Passed", result("a", "Passed", 2, "n1"))
			e.Baseline = true
			return e
		}(), OutcomeMeasured},
		{"errored run", env("Error", result("a", "Error", 0, "n1")), OutcomeInconclusive},
		{"cancelled run", env("Cancelled", result("a", "Passed", 2, "n1")), OutcomeInconclusive},
		{"run passed but a result skipped", env("Passed", result("a", "Passed", 2, "n1"), result("b", "Skipped", 0, "n1")), OutcomeInconclusive},
		{"unknown phase string", env("Passed", result("a", "Quantum", 2, "n1")), OutcomeInconclusive},
		{"synthetic error beside a pass", env("Passed", result("a", "Passed", 2, "n1"),
			contract.TestResult{Name: "resolve", Phase: "Error"}), OutcomeInconclusive},
	}
	for _, c := range cases {
		if got := outcomes(t, c.e)["n1"]; got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestFailureNeedsAMeasurement(t *testing.T) {
	meas := result("a", "Failed", 0, "n1")
	meas.Violations = []contract.Violation{{Cause: "Measurement"}}
	evid := result("a", "Failed", 0, "n1")
	evid.Violations = []contract.Violation{{Cause: "Evidence"}}
	auth := result("a", "Failed", 0, "n1")
	auth.Violations = []contract.Violation{{Cause: "Authoring"}}
	legacy := result("a", "Failed", 0, "n1")

	for name, tc := range map[string]struct {
		r    contract.TestResult
		want Outcome
	}{
		"measurement":                    {meas, OutcomeFailed},
		"evidence":                       {evid, OutcomeInconclusive},
		"authoring":                      {auth, OutcomeInconclusive},
		"no violations (older producer)": {legacy, OutcomeFailed},
	} {
		if got := outcomes(t, env("Failed", tc.r))["n1"]; got != tc.want {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}

func TestVerdictsAreJudgedPerNode(t *testing.T) {
	bad := result("a", "Failed", 0, "n2")
	bad.Violations = []contract.Violation{{Cause: "Measurement"}}
	e := env("Failed", result("a", "Passed", 1, "n1"), bad)
	got := outcomes(t, e)
	// n1's own results passed, but the run did not: it is not promoted.
	if got["n1"] != OutcomeInconclusive || got["n2"] != OutcomeFailed {
		t.Errorf("got %v", got)
	}
}

func TestANodeNoResultNamesIsNotPromoted(t *testing.T) {
	e := env("Passed", result("a", "Passed", 1, "n1"))
	e.Progress = &contract.Progress{PlannedExecutions: 2, Nodes: []string{"n1", "n2"}}
	got := outcomes(t, e)
	if got["n1"] != OutcomePassed || got["n2"] != OutcomeInconclusive {
		t.Errorf("got %v", got)
	}
}

func TestLocalRunNamesItsNodeInTheRun(t *testing.T) {
	e := env("Passed")
	e.Run.Namespace, e.Run.Name = "local", "host-a"
	if got := outcomes(t, e)["host-a"]; got != OutcomeInconclusive {
		t.Errorf("a local run with no results must not promote, got %s", got)
	}
}

func TestEnvelopeNamingNoNodeIsRefused(t *testing.T) {
	if _, err := Decide(env("Passed")); err == nil {
		t.Fatal("an envelope that names no node must be an error, not a silent no-op")
	}
}

func TestCheckpointsAreNotVerdicts(t *testing.T) {
	e := env("Running", result("a", "Running", 0, "n1"))
	e.Reason = contract.ReasonCheckpoint
	if _, err := Decide(e); err == nil {
		t.Fatal("a checkpoint must not decide anything")
	}
}

func TestLatestWinsRegardlessOfOrderAndDedupes(t *testing.T) {
	old := env("Failed", result("a", "Failed", 0, "n1"))
	old.DeliveryID = "old"
	old.SentAt = old.SentAt.Add(-time.Hour)
	newer := env("Passed", result("a", "Passed", 1, "n1"))
	newer.DeliveryID = "new"
	for _, order := range [][]*contract.Envelope{{old, newer}, {newer, old}, {newer, old, newer}} {
		m, errs := Latest(order)
		if len(errs) != 0 {
			t.Fatal(errs)
		}
		if m["n1"].Outcome != OutcomePassed || m["n1"].DeliveryID != "new" {
			t.Errorf("order %d: got %+v", len(order), m["n1"])
		}
	}
}
