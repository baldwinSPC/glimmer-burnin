package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
)

// sealedNodeRun files one node's run the way `burnin run` does and seals it.
func sealedNodeRun(t *testing.T, node, tflops string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), node)
	env := contract.Envelope{
		Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
		DeliveryID:  "d-" + node,
		Run:         contract.RunRef{Namespace: "local", Name: node, UID: "uid-" + node},
		Fingerprint: map[string]string{node: "kernel=6.11.0 os=Ubuntu 24.04.3 LTS arch=amd64"},
		Results: []contract.TestResult{{Name: "gemm", Kind: "gemm-sweep", Scope: "Node", Phase: "Passed",
			Metrics: map[string]string{"sustainedThroughputTflops": tflops, "gpuName": "AMD Instinct MI300X", "deviceCount": "8"}}},
	}
	if err := writeJSON(filepath.Join(dir, "envelopes", "001-RunPhaseChanged.json"), env); err != nil {
		t.Fatal(err)
	}
	if err := sealDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func exitCode(err error) int {
	var ex *exitErr
	if err == nil {
		return 0
	}
	if errors.As(err, &ex) {
		return ex.code
	}
	return -1
}

func TestLibraryBuildFromTheCommandLine(t *testing.T) {
	var args []string
	for i, v := range []string{"1300", "1310", "1290", "1305", "1295"} {
		args = append(args, "--results-dir", sealedNodeRun(t, "mi-"+strconv.Itoa(i), v))
	}
	lib := t.TempDir()
	build := append([]string{"build", "--library", lib, "--driver-version", "6.4.1"}, args...)
	if err := runLibrary(build); err != nil {
		t.Fatalf("build: %v", err)
	}
	e, path, err := modelbaseline.Latest(lib, modelbaseline.Signature{GPUModel: "AMD Instinct MI300X", GPUCount: 8, DriverVersion: "6.4.1"})
	if err != nil || e == nil || filepath.Base(path) != "r0001.json" || e.Metrics["gemm/sustainedThroughputTflops"].Median != 1300 {
		t.Fatalf("library entry = %+v at %s, %v", e, path, err)
	}
	// Same inputs again: nothing new is written, and that is not an error.
	if err := runLibrary(build); err != nil {
		t.Errorf("rebuild: %v", err)
	}
	if revs, _ := modelbaseline.Revisions(lib, e.Key); len(revs) != 1 {
		t.Errorf("revisions = %v, want one", revs)
	}

	// An unsealed directory is refused.
	unsealed := sealedNodeRun(t, "mi-x", "1300")
	if err := os.Remove(filepath.Join(unsealed, sumsFile)); err != nil {
		t.Fatal(err)
	}
	if err := runLibrary([]string{"build", "--library", lib, "--results-dir", unsealed}); exitCode(err) != exitError {
		t.Errorf("unsealed input: %v, want exit %d", err, exitError)
	}
}

func TestOutliersFromTheCommandLine(t *testing.T) {
	var args []string
	for i, v := range []string{"1300", "1310", "1290", "1305", "1295", "1100"} {
		args = append(args, "--results-dir", sealedNodeRun(t, "mi-"+strconv.Itoa(i), v))
	}
	// sustainedThroughputTflops is a registered floor (Min), so the default
	// tail is Low and the node 15% behind its five siblings fails.
	if err := runOutliers(append([]string{"--metric", "gemm/sustainedThroughputTflops"}, args...)); exitCode(err) != exitFail {
		t.Errorf("slow node: %v, want exit %d", err, exitFail)
	}
	// Without it the five agree.
	if err := runOutliers(append([]string{"--metric", "gemm/sustainedThroughputTflops", "--json"}, args[:10]...)); err != nil {
		t.Errorf("healthy fleet: %v", err)
	}
	// A node FASTER than its siblings is not failed under the default Low tail,
	// and is under Both.
	fast := append(append([]string(nil), args[:10]...), "--results-dir", sealedNodeRun(t, "mi-fast", "1500"))
	if err := runOutliers(append([]string{"--metric", "gemm/sustainedThroughputTflops"}, fast...)); err != nil {
		t.Errorf("fast node under the default tail: %v", err)
	}
	if err := runOutliers(append([]string{"--metric", "gemm/sustainedThroughputTflops", "--tail", "Both"}, fast...)); exitCode(err) != exitFail {
		t.Errorf("fast node under Both: %v, want exit %d", err, exitFail)
	}
	// Too few peers is not a pass.
	if err := runOutliers(append([]string{"--metric", "gemm/sustainedThroughputTflops"}, args[:6]...)); exitCode(err) != exitError {
		t.Errorf("three nodes: %v, want exit %d", err, exitError)
	}
	// A metric nobody reported fails every node closed.
	if err := runOutliers(append([]string{"--metric", "gemm/absentTflops"}, args...)); exitCode(err) != exitFail {
		t.Errorf("absent metric: %v, want exit %d", err, exitFail)
	}
}

func TestRunResolvesFromBaselineFromTheLibrary(t *testing.T) {
	var dirs []string
	for i, v := range []string{"1300", "1310", "1290", "1305", "1295"} {
		dirs = append(dirs, "--results-dir", sealedNodeRun(t, "mi-"+strconv.Itoa(i), v))
	}
	lib := t.TempDir()
	if err := runLibrary(append([]string{"build", "--library", lib}, dirs...)); err != nil {
		t.Fatal(err)
	}
	const body = `apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata: {name: p}
spec:
  tests:
  - inline:
      kind: gemm-sweep
      thresholds:
      - metric: sustainedThroughputTflops
        comparison: GreaterThanOrEqual
        fromBaseline: {baseline: amd-instinct-mi300x-x8, key: gemm/sustainedThroughputTflops, relativeTolerance: "0.05"}
`
	s, err := loadSuite([]string{writeSuite(t, body)})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.buildPlan("", "n1", 0, nil); err == nil || !strings.Contains(err.Error(), "no baseline source") {
		t.Errorf("without --baseline-library: %v", err)
	}
	s.library = lib
	p, _, err := s.buildPlan("", "n1", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// median 1300, 5% below: 1235.
	th := p.Tests[0].Spec.Thresholds[0]
	if th.Value != "1235" || th.FromBaseline.Resolved == nil || th.FromBaseline.Resolved.Revision != 1 {
		t.Errorf("pinned = %+v", th)
	}
}

func TestLibraryCRDCarriesTheExactBytes(t *testing.T) {
	var dirs []string
	for i, v := range []string{"1300", "1310", "1290", "1305", "1295"} {
		dirs = append(dirs, "--results-dir", sealedNodeRun(t, "mi-"+strconv.Itoa(i), v))
	}
	lib := t.TempDir()
	if err := runLibrary(append([]string{"build", "--library", lib}, dirs...)); err != nil {
		t.Fatal(err)
	}
	revs, _ := modelbaseline.Revisions(lib, "amd-instinct-mi300x-x8")
	data, _ := os.ReadFile(revs[0])
	b, err := api.NewBurnInBaseline("burnin", data)
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "amd-instinct-mi300x-x8" || b.Spec.Entry != string(data) || b.Spec.Revision != 1 {
		t.Errorf("object = %+v", b.ObjectMeta)
	}
	if _, err := b.LibraryEntry(); err != nil {
		t.Errorf("a fresh object does not verify: %v", err)
	}
	b.Spec.Revision = 2
	if _, err := b.LibraryEntry(); err == nil {
		t.Error("a revision that disagrees with the entry verified")
	}
	if err := runLibrary([]string{"crd", "--entry", revs[0]}); err != nil {
		t.Errorf("crd: %v", err)
	}
}
