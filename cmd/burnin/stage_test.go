package main

import (
	"strings"
	"testing"
)

// A stage runs its members together only under the operator. burnin run
// executes tests one after another, so it would apply no combined load; it
// refuses the profile rather than warning, and names both ways out.
func TestBuildPlan_RefusesAStage(t *testing.T) {
	body := `apiVersion: burnin.glimmer.ai/v1alpha1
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
  runner:
    image: example.invalid/runner:test
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: b
spec:
  kind: custom
  runner:
    image: example.invalid/runner:test
`
	s, err := loadSuite([]string{writeSuite(t, body)})
	if err != nil {
		t.Fatalf("loadSuite: %v", err)
	}
	_, _, err = s.buildPlan("", "n1", 0, nil)
	if err == nil {
		t.Fatal("a staged profile was planned for burnin run, which would run its members apart")
	}
	for _, want := range []string{`stage "mix"`, "one after another", "under the operator", "remove the stage field"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not say %q", err, want)
		}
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
