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
	p, err := tryPlanFor(t, image, hostPath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func tryPlanFor(t *testing.T, image, hostPath string) (localrun.Plan, error) {
	t.Helper()
	suite := strings.Replace(strings.Replace(policySuite, "%s", image, 1), "%s", hostPath, 1)
	s, err := loadSuite([]string{writeSuite(t, suite)})
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := s.buildPlan("", "n1", 0, nil)
	return p, err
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
		p, err := tryPlanFor(t, tc.image, tc.path)
		if err != nil {
			// The plan's own host-access deny-list (pkg/plan) can refuse first;
			// that is the same outcome, one step earlier.
			if !strings.Contains(err.Error(), `"smoke"`) {
				t.Errorf("image %q path %q: plan refused without naming the test: %v", tc.image, tc.path, err)
			}
			continue
		}
		err = checkPolicy(p, pol)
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

func TestMergeRefusesUnsealedOrEditedInputs(t *testing.T) {
	dir := t.TempDir()
	if err := writeJSON(filepath.Join(dir, "ranks", "rank-00.json"), rankRec(0, 2, "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := checkSeals([]string{dir}, false); err == nil || !strings.Contains(err.Error(), "not sealed") {
		t.Errorf("unsealed input: err = %v", err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := checkSeals([]string{dir}, false); err != nil {
		t.Errorf("sealed input refused: %v", err)
	}
	if err := writeJSON(filepath.Join(dir, "ranks", "rank-00.json"), rankRec(0, 2, "tampered")); err != nil {
		t.Fatal(err)
	}
	if _, err := checkSeals([]string{dir}, false); err == nil || !strings.Contains(err.Error(), "has changed") {
		t.Errorf("edited input: err = %v", err)
	}
	in, err := checkSeals([]string{dir}, true)
	if err != nil || !in.AllowUnsealed || len(in.Unsealed) != 1 || in.Unsealed[0].Dir != dir || in.Note == "" {
		t.Errorf("--allow-unsealed did not record the edited input: %+v, err %v", in, err)
	}
}

func TestRankRecordsCarryTheCollectiveIDAndRunRequiresOne(t *testing.T) {
	dir := t.TempDir()
	rank, rz := int32(1), &localrun.Rendezvous{NRanks: 2, RootHost: "h", CollectiveID: "run-12345678"}
	rz.Rank = &rank
	plan := localrun.Plan{Tests: []localrun.PlannedTest{{Name: "compute-smoke", Required: true}}}
	if err := writeResults(dir, sampleReport(), rz, plan); err != nil {
		t.Fatal(err)
	}
	recs, err := loadRankRecords([]string{dir})
	if err != nil || len(recs) != 1 || recs[0].CollectiveID != "run-12345678" {
		t.Fatalf("records = %+v, err %v", recs, err)
	}
	if checkCollectiveID("") == nil || checkCollectiveID("short") == nil || checkCollectiveID("has space 12345") == nil {
		t.Error("an unusable collective id was accepted")
	}
	if err := checkCollectiveID("run-12345678"); err != nil {
		t.Error(err)
	}
}

func TestRunRefusesRankWithoutCollectiveIDAndTheReverse(t *testing.T) {
	err := runRun([]string{"-f", "no-such-suite.yaml", "--node", "a", "--rank", "0", "--nranks", "2"})
	if err == nil || !strings.Contains(err.Error(), "--rank needs --collective-id") {
		t.Errorf("--rank without --collective-id: err = %v", err)
	}
	err = runRun([]string{"-f", "no-such-suite.yaml", "--node", "a", "--rank", "0", "--nranks", "2", "--collective-id", "c1"})
	if err == nil || !strings.Contains(err.Error(), "8-128 characters") {
		t.Errorf("short --collective-id: err = %v", err)
	}
	err = runRun([]string{"-f", "no-such-suite.yaml", "--node", "a", "--collective-id", "run-12345678"})
	if err == nil || !strings.Contains(err.Error(), "only for --rank runs") && !strings.Contains(err.Error(), "is for --rank runs") {
		t.Errorf("--collective-id without --rank: err = %v", err)
	}
}

func TestReportAndSanitizeWritePrivately(t *testing.T) {
	out := filepath.Join(t.TempDir(), "rep", "sub")
	if err := privateDir(out); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(out, "x.html")
	if err := createPrivateFile(f, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if mode(t, f) != 0o600 || mode(t, out) != 0o700 {
		t.Errorf("modes %o %o", mode(t, f), mode(t, out))
	}
}
