package main

import (
	"strings"
	"testing"
)

// A combined-load soak only means something when its members hold load at the
// same time. This dispatcher runs tests one after another, so it must refuse
// the profile rather than report the members' sequential results as a
// combined load (#940).
func TestBareMetalRefusesAConcurrentGroup(t *testing.T) {
	const suite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: burn
spec:
  kind: gpu-burn
  durationSeconds: 60
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: mem
spec:
  kind: memory-stress
  durationSeconds: 60
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: combined
spec:
  tests:
    - testRef: burn
    - testRef: mem
  concurrentGroups:
    - name: combined-load
      tests: [burn, mem]
      durationSeconds: 600
`
	s, err := loadSuite([]string{writeSuite(t, suite)})
	if err != nil {
		t.Fatalf("loadSuite: %v", err)
	}
	_, _, err = s.buildPlan("", "n1", 0, nil)
	if err == nil || !strings.Contains(err.Error(), "combined-load") || !strings.Contains(err.Error(), "in-cluster") {
		t.Fatalf("buildPlan = %v, want a refusal naming the group", err)
	}
}

// `burnin plan estimate` costs a concurrent group as its longest member, not
// the sum of its members (#966): they run at the same time on each node.
func TestPlanEstimateCountsAGroupOnce(t *testing.T) {
	const suite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: burn
spec:
  kind: gpu-burn
  durationSeconds: 60
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: mem
spec:
  kind: memory-stress
  durationSeconds: 60
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: combined
spec:
  tests:
    - testRef: burn
    - testRef: mem
  concurrentGroups:
    - name: combined-load
      tests: [burn, mem]
      durationSeconds: 3600
`
	var out strings.Builder
	if err := runEstimate([]string{"-f", writeSuite(t, suite), "--nodes", "2", "--max-concurrent-nodes", "2"}, &out); err != nil {
		t.Fatal(err)
	}
	// One wave of the group's one-hour window, not two hours of members.
	for _, want := range []string{"wall-clock  1h0m0s", "node-hours  2.0", "[group combined-load]"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}
