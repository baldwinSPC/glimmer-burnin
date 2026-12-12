package main

import (
	"strings"
	"testing"
)

const stageSuite = `apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: p
spec:
  tests:
    - testRef: a
      stage: mix
    - testRef: b
      stage: mix
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: a
spec:
  kind: custom
  durationSeconds: 300
  runner:
    image: example.invalid/runner:test
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: b
spec:
  kind: custom
  durationSeconds: 900
  runner:
    image: example.invalid/runner:test
`

// A stage is carried into the local plan and run concurrently by pkg/localrun,
// so buildPlan pins it rather than warning that it will run one after another.
func TestBuildPlan_CarriesAStageAndPinsItsWindow(t *testing.T) {
	s, err := loadSuite([]string{writeSuite(t, stageSuite)})
	if err != nil {
		t.Fatalf("loadSuite: %v", err)
	}
	p, warnings, err := s.buildPlan("", "n1", 0, nil)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	if len(p.Tests) != 2 {
		t.Fatalf("tests = %d, want both members planned", len(p.Tests))
	}
	for _, pt := range p.Tests {
		if pt.Stage != "mix" {
			t.Errorf("%s: stage = %q, want mix", pt.Name, pt.Stage)
		}
		if pt.Spec.DurationSeconds != 900 {
			t.Errorf("%s: durationSeconds = %d, want the stage's combined window 900", pt.Name, pt.Spec.DurationSeconds)
		}
	}
	if joined := strings.Join(warnings, " "); strings.Contains(joined, "one after another") {
		t.Errorf("a stage is no longer run sequentially, but buildPlan still says so: %v", warnings)
	}
}

// The operator's stage rules refuse here too, before a container starts.
func TestBuildPlan_RefusesAOneMemberStage(t *testing.T) {
	body := strings.Replace(stageSuite, "    - testRef: b\n      stage: mix\n", "    - testRef: b\n", 1)
	s, err := loadSuite([]string{writeSuite(t, body)})
	if err != nil {
		t.Fatalf("loadSuite: %v", err)
	}
	if _, _, err := s.buildPlan("", "n1", 0, nil); err == nil || !strings.Contains(err.Error(), "one member") {
		t.Fatalf("a one-member stage must be refused, got %v", err)
	}
}

// `burnin plan estimate` costs a stage as its longest member, not the sum of
// its members: they run at the same time on each node.
func TestPlanEstimateCountsAStageOnce(t *testing.T) {
	const suite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: burn
spec:
  kind: gpu-burn
  durationSeconds: 3600
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: mem
spec:
  kind: memory-stress
  durationSeconds: 1800
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: combined
spec:
  tests:
    - testRef: burn
      stage: combined-load
    - testRef: mem
      stage: combined-load
`
	var out strings.Builder
	if err := runEstimate([]string{"-f", writeSuite(t, suite), "--nodes", "2", "--max-concurrent-nodes", "2"}, &out); err != nil {
		t.Fatal(err)
	}
	// One wave of the stage's one-hour window, not an hour and a half of members.
	for _, want := range []string{"wall-clock  1h0m0s", "node-hours  2.0", "[stage combined-load]"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}
