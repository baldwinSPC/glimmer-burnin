// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// What `burnin predict` prints is a BurnInTest the suite loader reads back,
// with every threshold marked predicted and lint-clean for its kind.
func TestPredictPrintsALoadablePredictedTest(t *testing.T) {
	var out bytes.Buffer
	if err := predictTo(&out, []string{"--device", "10de:2330"}); err != nil {
		t.Fatal(err)
	}
	s := &suite{Profiles: map[string]*api.BurnInProfile{}, Tests: map[string]*api.BurnInTest{}}
	if err := s.readAll(strings.NewReader(out.String()), "predict"); err != nil {
		t.Fatalf("output does not load: %v\n%s", err, out.String())
	}
	bt, ok := s.Tests["predicted-10de-2330-memory-bw"]
	if !ok {
		t.Fatalf("no test of the default name in:\n%s", out.String())
	}
	if bt.Annotations["burnin.glimmer.ai/provenance"] != "predicted" {
		t.Errorf("object provenance annotation = %q", bt.Annotations["burnin.glimmer.ai/provenance"])
	}
	got := map[string]string{}
	for _, th := range bt.Spec.Thresholds {
		if th.Provenance != contract.ProvenancePredicted {
			t.Errorf("%s: provenance %q, want predicted", th.Metric, th.Provenance)
		}
		got[th.Metric] = th.Value
	}
	want := map[string]string{
		"hostToDeviceBandwidthGBs": "32", "deviceToHostBandwidthGBs": "32",
		"peerReadBandwidthGBs": "225", "peerWriteBandwidthGBs": "225",
	}
	for m, v := range want {
		if got[m] != v {
			t.Errorf("%s = %q, want %q", m, got[m], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got thresholds %v, want exactly %v", got, want)
	}
	if probs := verdict.ValidateThresholdsForKind(bt.Spec.Kind, bt.Spec.Thresholds); len(probs) != 0 {
		t.Errorf("printed thresholds do not lint clean: %v", probs)
	}
	if q := bt.Spec.Resources.Limits["nvidia.com/gpu"]; q.String() != "8" {
		t.Errorf("gpu limit %q, want the reference platform's 8", q.String())
	}
	if !strings.Contains(out.String(), "NOT GATED: memoryBandwidthGBs") {
		t.Error("the ungated metric and its reason are not in the output")
	}
}

func TestPredictWithAReferenceLoosens(t *testing.T) {
	var out bytes.Buffer
	err := predictTo(&out, []string{"--device", "1002:74a5", "--reference", "1002:74a1",
		"--reference-value", "memoryBandwidthGBs=3000", "--reference-source", "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "value: \"2377\"") || !strings.Contains(out.String(), "fixture") {
		t.Errorf("want the reference-loosened floor 2377 and its source in:\n%s", out.String())
	}
}

func TestPredictRefuses(t *testing.T) {
	for name, args := range map[string][]string{
		"no device":            {},
		"uncatalogued":         {"--device", "10de:ffff"},
		"malformed":            {"--device", "10de2330"},
		"value, no reference":  {"--device", "10de:2330", "--reference-value", "hostToDeviceBandwidthGBs=50"},
		"reference, no values": {"--device", "10de:2330", "--reference", "10de:2335"},
		"bad value":            {"--device", "10de:2330", "--reference", "10de:2335", "--reference-value", "hostToDeviceBandwidthGBs=NaN"},
		"nothing predictable":  {"--device", "10de:2e12"},
		"negative --gpus":      {"--device", "10de:2330", "--gpus", "-1"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := predictTo(&out, args); err == nil {
				t.Fatalf("accepted; printed:\n%s", out.String())
			}
			if out.Len() != 0 {
				t.Errorf("refused but still printed:\n%s", out.String())
			}
		})
	}
}

// --kind gemm-sweep prints a test and a profile the loader reads back, with a
// predicted achievedTflops floor on each precision variant that has one and
// none on the rest.
func TestPredictGEMMPrintsALoadablePredictedSweep(t *testing.T) {
	var out bytes.Buffer
	if err := predictTo(&out, []string{"--kind", "gemm-sweep", "--device", "10de:2bb1", "--gpus", "4"}); err != nil {
		t.Fatal(err)
	}
	s := &suite{Profiles: map[string]*api.BurnInProfile{}, Tests: map[string]*api.BurnInTest{}}
	if err := s.readAll(strings.NewReader(out.String()), "predict"); err != nil {
		t.Fatalf("output does not load: %v\n%s", err, out.String())
	}
	const name = "predicted-10de-2bb1-gemm-sweep"
	bt, ok := s.Tests[name]
	if !ok || bt.Spec.Kind != contract.KindGemmSweep || len(bt.Spec.Thresholds) != 0 {
		t.Fatalf("want a gemm-sweep test %s with no thresholds of its own in:\n%s", name, out.String())
	}
	prof, ok := s.Profiles[name]
	if !ok || len(prof.Spec.Tests) != 1 {
		t.Fatalf("no profile %s in:\n%s", name, out.String())
	}
	gated := map[string][]api.Threshold{}
	for _, v := range prof.Spec.Tests[0].Variants {
		if v.Axes["precision"] != v.Name {
			t.Errorf("variant %s has precision axis %q", v.Name, v.Axes["precision"])
		}
		if len(v.Thresholds) > 0 {
			gated[v.Name] = v.Thresholds
		}
	}
	if q := bt.Spec.Resources.Limits["nvidia.com/gpu"]; q.String() != "4" {
		t.Errorf("gpu limit %q, want --gpus 4", q.String())
	}
	if len(prof.Spec.Tests[0].Variants) != 5 {
		t.Errorf("want all five precisions swept, got %d", len(prof.Spec.Tests[0].Variants))
	}
	fp4 := gated["fp4"]
	if len(gated) != 1 || len(fp4) != 1 || fp4[0].Metric != "achievedTflops" || fp4[0].Value != "63.24" ||
		fp4[0].Provenance != contract.ProvenancePredicted {
		t.Errorf("want only fp4 gated at achievedTflops >= 63.24 predicted, got %+v", gated)
	}
	if probs := verdict.ValidateThresholdsForKind(contract.KindGemmSweep, fp4); len(probs) != 0 {
		t.Errorf("fp4 floor does not lint clean: %v", probs)
	}
}

func TestPredictGEMMRefuses(t *testing.T) {
	for name, args := range map[string][]string{
		"not in the image": {"--kind", "gemm-sweep", "--device", "10de:2330"},
		"the reference":    {"--kind", "gemm-sweep", "--device", "10de:2e12"},
		"with a reference": {"--kind", "gemm-sweep", "--device", "10de:2bb1", "--reference", "10de:2e12", "--reference-value", "fp4=1"},
		"unknown kind":     {"--kind", "nccl", "--device", "10de:2330"},
		"no device count":  {"--kind", "gemm-sweep", "--device", "10de:2bb1"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := predictTo(&out, args); err == nil || out.Len() != 0 {
				t.Fatalf("err %v; printed:\n%s", err, out.String())
			}
		})
	}
}

// Every predicted test requests the node's accelerators. A part whose catalog
// entry states no count (the RTX PRO 6000s) needs --gpus, and is refused
// without it: a predicted memory-bw test with no request ran on a 4-GPU node,
// was given no device, and skipped with "libcuda.so.1 is not present".
func TestPredictedTestsAlwaysRequestTheAccelerators(t *testing.T) {
	var out bytes.Buffer
	// 10de:2bb1 (RTX PRO 6000 Workstation): the catalog has no GPUsPerNode
	// for it. The Server Edition (2bb5) now has a measured count of 4.
	err := predictTo(&out, []string{"--device", "10de:2bb1"})
	if err == nil || out.Len() != 0 {
		t.Fatalf("a part with no catalog count was predicted without --gpus (err %v):\n%s", err, out.String())
	}
	if !strings.Contains(err.Error(), "--gpus") {
		t.Errorf("the refusal does not name the fix: %v", err)
	}
	for _, c := range []struct {
		args     []string
		resource string
		want     string
	}{
		{[]string{"--device", "10de:2bb5", "--gpus", "4"}, "nvidia.com/gpu", "4"},
		{[]string{"--device", "10de:2330"}, "nvidia.com/gpu", "8"},
		{[]string{"--device", "10de:2330", "--gpus", "2"}, "nvidia.com/gpu", "2"},
		{[]string{"--device", "1002:74a1"}, "amd.com/gpu", "8"},
	} {
		out.Reset()
		if err := predictTo(&out, c.args); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		s := &suite{Profiles: map[string]*api.BurnInProfile{}, Tests: map[string]*api.BurnInTest{}}
		if err := s.readAll(strings.NewReader(out.String()), "predict"); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		for name, bt := range s.Tests {
			if q := bt.Spec.Resources.Limits[corev1.ResourceName(c.resource)]; q.String() != c.want {
				t.Errorf("%v: %s requests %s %q, want %q", c.args, name, c.resource, q.String(), c.want)
			}
		}
	}
}

// predictedGoldens are `burnin predict` invocations whose output is checked in
// under testdata/predicted, so pkg/localrun's tests can run a predicted suite
// through the launch path `burnin run` uses (TestEveryGPUTestInAShippedSuiteGetsTheGPUs).
var predictedGoldens = map[string][]string{
	// The part and count of the 4x RTX PRO 6000 host whose request-free
	// predicted memory-bw test skipped for want of a GPU.
	"rtx-pro-6000-server-memory-bw": {"--device", "10de:2bb5", "--gpus", "4"},
	"rtx-pro-6000-ws-gemm-sweep":    {"--kind", "gemm-sweep", "--device", "10de:2bb1", "--gpus", "4"},
	"h100-memory-bw":                {"--device", "10de:2330"},
	"mi300x-memory-bw":              {"--device", "1002:74a1"},
}

func TestPredictedSuitesMatchGolden(t *testing.T) {
	for name, args := range predictedGoldens {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := predictTo(&out, args); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "predicted", name+".yaml")
			if os.Getenv("UPDATE_GOLDEN") != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path) // #nosec G304 -- a fixed name under testdata
			if err != nil {
				t.Fatalf("%v (run with UPDATE_GOLDEN=1)", err)
			}
			if !bytes.Equal(want, out.Bytes()) {
				t.Errorf("%s differs from `burnin predict %s`; regenerate with UPDATE_GOLDEN=1", path, strings.Join(args, " "))
			}
		})
	}
}
