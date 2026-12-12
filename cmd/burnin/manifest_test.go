package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const manifestSuite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: fw
spec:
  kind: fingerprint-probe
  runner:
    image: example.invalid/fingerprint-probe:v1
  thresholds:
    - {metric: biosVersionConformant, comparison: Equal, value: "1"}
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  manifestRef: {name: expected}
  tests:
    - testRef: fw
`

const manifestCM = `
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: expected
data:
  manifest.json: '{"components": [{"metric": "biosVersion", "allowed": ["2.3.4"]}]}'
`

func TestManifestFromTheSuitesConfigMap(t *testing.T) {
	s, err := loadSuite([]string{writeSuite(t, manifestSuite+manifestCM)})
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := s.buildPlan("", "n1", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.pinManifest(&p, "", ""); err != nil {
		t.Fatal(err)
	}
	if m := p.Tests[0].Manifest; m == nil || m.Components[0].Metric != "biosVersion" {
		t.Fatalf("manifest not pinned: %+v", m)
	}
}

func TestManifestFlagOverridesAndAMissingOneRefuses(t *testing.T) {
	s, err := loadSuite([]string{writeSuite(t, manifestSuite)})
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := s.buildPlan("", "n1", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The profile names a ConfigMap the suite does not hold.
	if err := s.pinManifest(&p, "", ""); err == nil || !strings.Contains(err.Error(), "--manifest") {
		t.Fatalf("missing manifest: err = %v, want a refusal pointing at --manifest", err)
	}

	file := filepath.Join(t.TempDir(), "m.json")
	if err := os.WriteFile(file, []byte(`{"components": [{"metric": "gpuVbiosVersions", "allowed": ["1"]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.pinManifest(&p, "", file); err != nil {
		t.Fatal(err)
	}
	if m := p.Tests[0].Manifest; m == nil || m.Components[0].Metric != "gpuVbiosVersions" {
		t.Fatalf("--manifest not pinned: %+v", m)
	}

	if err := os.WriteFile(file, []byte(`{"components": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.pinManifest(&p, "", file); err == nil {
		t.Fatal("an empty manifest was accepted")
	}
}
