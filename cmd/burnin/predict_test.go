// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"strings"
	"testing"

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
	if err := predictTo(&out, []string{"--kind", "gemm-sweep", "--device", "10de:2bb1"}); err != nil {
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
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := predictTo(&out, args); err == nil || out.Len() != 0 {
				t.Fatalf("err %v; printed:\n%s", err, out.String())
			}
		})
	}
}
