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
