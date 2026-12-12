package main

import (
	"strings"
	"testing"
)

// A stage runs its members together only under the operator. Here they run one
// after another, which is still an honest verdict per test, but the combined
// load is not reproduced and the operator must be told so.
func TestBuildPlan_WarnsThatAStageRunsSequentially(t *testing.T) {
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
	p, warnings, err := s.buildPlan("", "n1", 0, nil)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	if len(p.Tests) != 2 {
		t.Fatalf("tests = %d, want both members planned", len(p.Tests))
	}
	if joined := strings.Join(warnings, " "); !strings.Contains(joined, `stage "mix"`) ||
		!strings.Contains(joined, "one after another") {
		t.Errorf("a stage must be warned about: %v", warnings)
	}
}
