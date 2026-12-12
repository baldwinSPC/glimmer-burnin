// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package predict

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

func gemmBy(r GEMMResult) map[string]GEMMPrediction {
	out := map[string]GEMMPrediction{}
	for _, p := range r.Predictions {
		out[p.Precision] = p
	}
	return out
}

func gemmSkipped(r GEMMResult, prec string) string {
	for _, s := range r.Skipped {
		if s.Metric == prec {
			return s.Reason
		}
	}
	return ""
}

// Known answer. RTX PRO 6000 Workstation: dense FP4 peak 2000 (4000 sparse,
// halved). GB10 measured 90.354 of its dense 500. The larger part is not
// expected to beat the reference on the fixed problem, so expected = 90.354,
// floor = 90.354 x 0.7 = 63.2478, rounded down to 63.24, which is below the
// 1000 spec-fraction floor. FP8 and below have no citable dense peak on the
// reference, so they are left ungated.
func TestGEMMKnownAnswer(t *testing.T) {
	r := ForGEMM(mustLookup(t, hwcatalog.VendorNVIDIA, 0x2bb1), &GEMMReference)
	got := gemmBy(r)
	p, ok := got["fp4"]
	if !ok {
		t.Fatalf("no fp4 prediction; skipped %v", r.Skipped)
	}
	if p.Bound != 63.24 || p.Method != MethodReferenceRatio || p.Expected != 90.354 || p.Peak != 2000 {
		t.Errorf("fp4 = bound %g method %s expected %g peak %g, want 63.24 reference-ratio 90.354 2000",
			p.Bound, p.Method, p.Expected, p.Peak)
	}
	if th := p.Threshold(); th.Metric != MetricAchievedTflops || th.Value != "63.24" || th.Provenance != contract.ProvenancePredicted {
		t.Errorf("threshold = %+v", th)
	}
	if len(got) != 1 {
		t.Errorf("predicted %d precisions, want only fp4", len(got))
	}
	for _, prec := range []string{"fp8", "bf16", "tf32", "fp64"} {
		if gemmSkipped(r, prec) == "" {
			t.Errorf("%s neither predicted nor skipped with a reason", prec)
		}
	}
}

// A smaller part is scaled down by its peak ratio; a larger one is never
// scaled up.
func TestGEMMReferenceIsScaledDownNeverUp(t *testing.T) {
	part := mustLookup(t, hwcatalog.VendorNVIDIA, 0x2bb1)
	part.PeakFP4Tflops.Value = 250 // half the reference's 500
	p := gemmBy(ForGEMM(part, &GEMMReference))["fp4"]
	if p.Expected != 90.354/2 || p.Bound != 31.62 {
		t.Errorf("half-size part: expected %g bound %g, want 45.177 and 31.62", p.Expected, p.Bound)
	}
	part.PeakFP4Tflops.Value = 1e6
	p = gemmBy(ForGEMM(part, &GEMMReference))["fp4"]
	if p.Expected != 90.354 {
		t.Errorf("huge part: expected %g, want the reference's own 90.354", p.Expected)
	}
}

func TestGEMMIsNotPredictedWhereTheRunnerCannotRunOrNothingIsMeasured(t *testing.T) {
	cases := map[string]struct {
		part hwcatalog.Entry
		ref  *Reference
		want string
	}{
		"Hopper is not in the image":    {mustLookup(t, hwcatalog.VendorNVIDIA, 0x2330), &GEMMReference, "no device code for sm_90"},
		"B200 is not in the image":      {mustLookup(t, hwcatalog.VendorNVIDIA, 0x2901), &GEMMReference, "no device code for sm_100"},
		"AMD has no gemm-sweep build":   {mustLookup(t, hwcatalog.VendorAMD, 0x74a1), &GEMMReference, "CUDA runner"},
		"no reference":                  {mustLookup(t, hwcatalog.VendorNVIDIA, 0x2bb1), nil, "no measured reference"},
		"the reference itself":          {mustLookup(t, hwcatalog.VendorNVIDIA, 0x2e12), &GEMMReference, "has been measured"},
		"no dense peaks in the catalog": {mustLookup(t, hwcatalog.VendorNVIDIA, 0x2bb5), &GEMMReference, "does not know this part's dense"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := ForGEMM(c.part, c.ref)
			if len(r.Predictions) != 0 {
				t.Fatalf("predicted %+v", r.Predictions)
			}
			if len(r.Skipped) != len(GEMMPrecisions) {
				t.Fatalf("skipped %d precisions, want all %d", len(r.Skipped), len(GEMMPrecisions))
			}
			if !strings.Contains(r.Skipped[0].Reason, c.want) {
				t.Errorf("reason %q does not say %q", r.Skipped[0].Reason, c.want)
			}
		})
	}
}

// The rules over the whole catalog: every floor is positive, at most
// SpecFraction of the dense peak, never above the reference's own measured
// value less the band, marked predicted and lint-clean for gemm-sweep.
func TestEveryGEMMPredictionObeysTheRules(t *testing.T) {
	for _, part := range hwcatalog.All() {
		r := ForGEMM(part, &GEMMReference)
		if len(r.Predictions)+len(r.Skipped) != len(GEMMPrecisions) {
			t.Errorf("%s: %d predicted + %d skipped, want every precision accounted for",
				part.Key, len(r.Predictions), len(r.Skipped))
		}
		var ths []contract.Threshold
		for _, p := range r.Predictions {
			if !(p.Bound > 0) || p.Bound > p.Peak*SpecFraction {
				t.Errorf("%s %s: bound %g not in (0, %g x %g]", part.Key, p.Precision, p.Bound, SpecFraction, p.Peak)
			}
			if p.Bound > GEMMReference.Measured[p.Precision]*(1-ReferenceBand) {
				t.Errorf("%s %s: bound %g is above the reference's measured value less the band", part.Key, p.Precision, p.Bound)
			}
			ths = append(ths, p.Threshold())
		}
		if probs := verdict.ValidateThresholdsForKind(GEMMKind, ths); len(probs) != 0 {
			t.Errorf("%s: %v", part.Key, probs)
		}
	}
}

// GEMMReference's values are the capture files', and the captures are from a
// GB10 running the image built for it.
func TestGEMMReferenceMatchesTheCaptures(t *testing.T) {
	if GEMMReference.Entry.Key != (hwcatalog.Key{Vendor: hwcatalog.VendorNVIDIA, Device: 0x2e12}) {
		t.Fatalf("reference entry %s, want GB10", GEMMReference.Entry.Key)
	}
	for _, prec := range GEMMPrecisions {
		f, err := os.Open(filepath.Join("..", "..", "..", "runners", "gemm-sweep", "testdata", prec+".stdout"))
		if err != nil {
			t.Fatal(err)
		}
		kv := map[string]string{}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if k, v, ok := strings.Cut(sc.Text(), "="); ok {
				kv[k] = v
			}
		}
		f.Close()
		if kv["gpu_name"] != "NVIDIA GB10" || kv["built_cuda_arch"] != "sm_121a" || kv["gemm_precision"] != prec {
			t.Errorf("%s capture: gpu %q arch %q precision %q", prec, kv["gpu_name"], kv["built_cuda_arch"], kv["gemm_precision"])
		}
		v, err := strconv.ParseFloat(kv["achieved_tflops"], 64)
		if err != nil || v != GEMMReference.Measured[prec] {
			t.Errorf("%s: capture says %q, GEMMReference says %g", prec, kv["achieved_tflops"], GEMMReference.Measured[prec])
		}
	}
}

// GEMMArchTargets is a claim about the image's build; hold it to the
// Dockerfile's per-platform defaults.
func TestGEMMArchTargetsMatchTheImage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "runners", "gemm-sweep", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"arm64) arch=sm_121a", "amd64) arch=sm_120a"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("Dockerfile no longer has %q: update GEMMArchTargets", want)
		}
	}
	if len(GEMMArchTargets) != 2 {
		t.Errorf("GEMMArchTargets = %v, want exactly the two image defaults", GEMMArchTargets)
	}
}
