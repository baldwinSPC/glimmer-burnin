// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
)

// entryFor builds an entry holding one metric of one test, with the values
// given, from single-node envelopes (axes make it a variant cell).
func entryFor(t *testing.T, test string, axes map[string]string, metric string, vals ...string) *modelbaseline.Entry {
	t.Helper()
	var in []modelbaseline.Input
	for i, v := range vals {
		n := "n" + strconv.Itoa(i)
		env := contract.Envelope{
			Version: contract.Version, Reason: contract.ReasonPhaseChanged, Phase: "Passed",
			Run: contract.RunRef{UID: "u" + n}, Fingerprint: map[string]string{n: "kernel=6.8"},
			Results: []contract.TestResult{{Name: test, Kind: "gemm-sweep", Scope: "Node", Phase: "Passed", VariantAxes: axes,
				Metrics: map[string]string{metric: v, "gpuName": "AMD Instinct MI300X"}}},
		}
		b, _ := json.Marshal(env)
		in = append(in, modelbaseline.Input{Name: n, Data: b})
	}
	e, err := modelbaseline.Build(in, modelbaseline.Options{Now: time.Unix(1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	e.Revision = 3
	return e
}

func source(entries map[string]*modelbaseline.Entry) BaselineSource {
	return func(name string) (*modelbaseline.Entry, string, error) {
		e := entries[name]
		if e == nil {
			return nil, "", nil
		}
		return e, strings.Repeat("d", 64), nil
	}
}

func TestResolveFromBaselinePinsValueAndProvenance(t *testing.T) {
	floor := api.Threshold{Metric: "sustainedThroughputTflops", Comparison: api.GTE,
		FromBaseline: &api.BaselineRule{Baseline: "mi300x", Sigma: "3"}}
	spec := api.BurnInTestSpec{Kind: api.KindGemmSweep, Thresholds: []api.Threshold{floor,
		{Metric: "xidEvents", Comparison: api.EQ, Value: "0"}}}
	// One plain execution and one variant cell, so both default keys are used.
	tests := ExpandVariants("gemm", spec, true, nil)
	tests = append(tests, ExpandVariants("gemm", spec, true, []api.TestVariant{{Name: "fp8", Axes: map[string]string{"precision": "fp8"}}})...)

	plain := entryFor(t, "gemm", nil, "sustainedThroughputTflops", "100", "101", "99", "100", "102")
	cell := entryFor(t, "gemm-fp8", map[string]string{"precision": "fp8"}, "sustainedThroughputTflops", "200", "202", "198", "200", "204")
	for k, m := range cell.Metrics {
		plain.Metrics[k] = m
	}
	if err := ResolveFromBaseline(tests, source(map[string]*modelbaseline.Entry{"mi300x": plain})); err != nil {
		t.Fatal(err)
	}
	// median 100, MAD 1: 100 - 3*1.4826 = 95.5522. Cell: median 200, MAD 2: 200 - 8.8956 = 191.104(4), down.
	for i, want := range []struct{ value, key string }{
		{"95.5522", "gemm/sustainedThroughputTflops"},
		{"191.104", "gemm-fp8/sustainedThroughputTflops[precision=fp8]"},
	} {
		th := tests[i].Spec.Thresholds[0]
		if th.Value != want.value || th.FromBaseline.Resolved == nil || th.FromBaseline.Resolved.MetricKey != want.key ||
			th.FromBaseline.Resolved.Revision != 3 || th.FromBaseline.Resolved.ContentDigest != strings.Repeat("d", 64) {
			t.Errorf("test %d: %+v %+v", i, th, th.FromBaseline.Resolved)
		}
		if tests[i].Spec.Thresholds[1].Value != "0" {
			t.Error("a plain threshold changed")
		}
	}
	// The source spec — the profile's — is untouched: resolution wrote to
	// copies, never through a shared pointer.
	if floor.Value != "" || floor.FromBaseline.Resolved != nil || spec.Thresholds[0].FromBaseline.Resolved != nil {
		t.Errorf("the profile was written to: %+v", spec.Thresholds[0])
	}
}

func TestResolveFromBaselineRefusals(t *testing.T) {
	e := entryFor(t, "gemm", nil, "sustainedThroughputTflops", "100", "101", "99", "100", "102")
	mk := func(th api.Threshold) []Test {
		return ExpandVariants("gemm", api.BurnInTestSpec{Kind: api.KindGemmSweep, Thresholds: []api.Threshold{th}}, true, nil)
	}
	rule := func() *api.BaselineRule { return &api.BaselineRule{Baseline: "mi300x", Quantile: "0.05"} }
	preResolved := rule()
	preResolved.Resolved = &api.ResolvedBaseline{Name: "mi300x"}
	src := source(map[string]*modelbaseline.Entry{"mi300x": e})
	for name, c := range map[string]struct {
		th  api.Threshold
		src BaselineSource
	}{
		"resolved by its author": {api.Threshold{Metric: "sustainedThroughputTflops", Comparison: api.GTE, FromBaseline: preResolved}, src},
		"value and fromBaseline": {api.Threshold{Metric: "sustainedThroughputTflops", Comparison: api.GTE, Value: "1", FromBaseline: rule()}, src},
		"no source":              {api.Threshold{Metric: "sustainedThroughputTflops", Comparison: api.GTE, FromBaseline: rule()}, nil},
		"absent baseline":        {api.Threshold{Metric: "sustainedThroughputTflops", Comparison: api.GTE, FromBaseline: &api.BaselineRule{Baseline: "other", Quantile: "0.05"}}, src},
		"absent metric":          {api.Threshold{Metric: "gemmTflops", Comparison: api.GTE, FromBaseline: rule()}, src},
		"source error": {api.Threshold{Metric: "sustainedThroughputTflops", Comparison: api.GTE, FromBaseline: rule()},
			func(string) (*modelbaseline.Entry, string, error) { return nil, "", errors.New("digest mismatch") }},
	} {
		if err := ResolveFromBaseline(mk(c.th), c.src); err == nil {
			t.Errorf("%s: resolved", name)
		}
	}
	// No fromBaseline anywhere needs no source at all.
	if err := ResolveFromBaseline(mk(api.Threshold{Metric: "xidEvents", Comparison: api.EQ, Value: "0"}), nil); err != nil {
		t.Errorf("a plain profile without a library: %v", err)
	}
}
