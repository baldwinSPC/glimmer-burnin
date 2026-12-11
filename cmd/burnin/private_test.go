package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestResultsAreCreatedPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "results")
	plan := localrun.Plan{Tests: []localrun.PlannedTest{{Name: "compute-smoke", Required: true}}}
	if err := writeResults(dir, sampleReport(), nil, plan); err != nil {
		t.Fatal(err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	n := 0
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		n++
		want := os.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if got := mode(t, p); got != want {
			t.Errorf("%s is %o, want %o", p, got, want)
		}
		return nil
	})
	if err != nil || n < 5 {
		t.Fatalf("walked %d entries, err %v", n, err)
	}
}

func TestAnExistingWorldReadableResultFileIsTightened(t *testing.T) {
	p := filepath.Join(t.TempDir(), "run.json")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if got := mode(t, p); got != 0o600 {
		t.Errorf("mode %o, want 600", got)
	}
}

func TestResultsAreNotWrittenThroughASymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "run.json")); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(filepath.Join(dir, "run.json"), []byte("x")); err == nil {
		t.Error("wrote through a symlinked file")
	}

	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(dir, "ranks")); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(filepath.Join(dir, "ranks", "rank-00.json"), []byte("x")); err == nil {
		t.Error("wrote through a symlinked subdirectory")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("victim was modified: %q", b)
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Errorf("files landed outside the results directory: %v", ents)
	}
}

const policySuite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: smoke
spec:
  kind: compute-smoke
  runner:
    image: %s
    hostPaths:
      - path: %s
        mountPath: /mnt/x
        type: Directory
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: smoke
`

func planFor(t *testing.T, image, hostPath string) localrun.Plan {
	t.Helper()
	suite := strings.Replace(strings.Replace(policySuite, "%s", image, 1), "%s", hostPath, 1)
	s, err := loadSuite([]string{writeSuite(t, suite)})
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := s.buildPlan("", "n1", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckPolicyRefusesASuiteThatNamesAnUnsafeImageOrMount(t *testing.T) {
	pinned := "registry.example/r@sha256:" + strings.Repeat("a", 64)
	pol := &localrun.Policy{}
	for _, tc := range []struct{ image, path, want string }{
		{"--privileged", "/dev/kmsg", "not a valid image reference"},
		{"registry.example/r:v1", "/dev/kmsg", "not pinned by digest"},
		{pinned, "/", "never mountable"},
		{pinned, "/etc", "never mountable"},
		{pinned, "/var/run/docker.sock", "control socket"},
		{pinned, "/home/u", "outside the allowed host paths"},
	} {
		err := checkPolicy(planFor(t, tc.image, tc.path), pol)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "test smoke") {
			t.Errorf("image %q path %q: err = %v, want %q naming the test", tc.image, tc.path, err, tc.want)
		}
	}
	if err := checkPolicy(planFor(t, pinned, "/dev/kmsg"), pol); err != nil {
		t.Errorf("a safe suite was refused: %v", err)
	}
}

func TestVerificationIsRequiredWhenConfiguredAndCosignIsMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var f policyFlags
	f.key = "/keys/cosign.pub"
	pol, err := f.build()
	if err != nil {
		t.Fatal(err)
	}
	pinned := "registry.example/r@sha256:" + strings.Repeat("a", 64)
	err = verifyPolicy(context.Background(), planFor(t, pinned, "/dev/kmsg"), pol)
	if err == nil || !strings.Contains(err.Error(), "was not found on PATH") {
		t.Errorf("err = %v, want a refusal for the missing cosign", err)
	}
}

func TestPolicyFlagsRefuseAnUnusableVerifierConfiguration(t *testing.T) {
	f := policyFlags{identity: "ci@example"} // no issuer
	if _, err := f.build(); err == nil {
		t.Error("keyless identity with no issuer was accepted")
	}
	f = policyFlags{}
	if pol, err := f.build(); err != nil || pol.Verify != nil {
		t.Errorf("no flags: err=%v verify=%v, want no verification", err, pol.Verify)
	}
}
