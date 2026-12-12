// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package predict

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
)

// GEMM floors: achievedTflops per gemm-sweep precision variant.
//
// The same rules as the bandwidth floors apply (at most SpecFraction of the
// dense peak; a reference loosens and never tightens; unknown is not
// predicted), with two more that the runner forces:
//
//   - A REFERENCE IS REQUIRED. gemm-sweep runs a fixed 1024x1024x1024 problem
//     in 128x128x128 tiles: 64 thread blocks, which cannot fill a large part
//     and finish in tens of microseconds. Throughput is set by that shape, not
//     by the part's peak. A healthy GB10 reaches about 9-18% of its dense
//     peak (GEMMReference), so a floor at half of peak alone would fail every
//     healthy part. Without a measured reference nothing is predicted.
//   - THE REFERENCE IS NEVER SCALED UP. Because the problem is fixed, a part
//     with a higher peak is not expected to do proportionally better on it.
//     The expected value is the reference's measured value times
//     min(1, target peak / reference peak): scaled down for a smaller part,
//     never up for a larger one. The floor is that, less ReferenceBand.
//
// Only parts the published gemm-sweep image runs on are predicted: it builds
// device code for GEMMArchTargets alone and refuses every other part before
// launching (runners/gemm-sweep/precision.h, archCovers).

// GEMMKind is the test kind the GEMM floors are for.
const GEMMKind = contract.KindGemmSweep

// MetricAchievedTflops is the gemm-sweep throughput metric.
const MetricAchievedTflops = "achievedTflops"

// GEMMPrecisions are the gemm-sweep precision axis values, in the order the
// variant-sweep sample lists them.
var GEMMPrecisions = []string{"fp4", "fp8", "bf16", "tf32", "fp64"}

// GEMMArchTargets are the compute targets the gemm-sweep image builds device
// code for (runners/gemm-sweep/Dockerfile: amd64 sm_120a, arm64 sm_121a).
// Held to the Dockerfile by TestGEMMArchTargetsMatchTheImage.
var GEMMArchTargets = []string{"sm_120", "sm_121"}

// GEMMReference is the measured part every GEMM floor is scaled from: a
// healthy NVIDIA GB10 running the published image, one capture per precision.
// The values are held to the capture files by TestGEMMReferenceMatchesTheCaptures.
var GEMMReference = func() Reference {
	e, _ := hwcatalog.Lookup(hwcatalog.VendorNVIDIA, 0x2e12)
	return Reference{
		Entry: e,
		Measured: map[string]float64{
			"fp4": 90.354, "fp8": 69.378, "bf16": 46.473, "tf32": 29.299, "fp64": 0.321,
		},
		Source: "runners/gemm-sweep/testdata/<precision>.stdout, achieved_tflops on an NVIDIA GB10 (sm_121a image)",
	}
}()

// GEMMPrediction is a predicted floor for one precision variant.
type GEMMPrediction struct {
	// Precision is the variant's precision axis value; the variant is named
	// after it, as in config/samples/variant-sweep.yaml.
	Precision string
	Prediction
}

// GEMMResult is every GEMM prediction for one part, and every precision left
// ungated. A Skip's Metric is the precision.
type GEMMResult struct {
	Part        hwcatalog.Entry
	Predictions []GEMMPrediction
	Skipped     []Skip
}

// Peak returns the catalog's dense peak for a gemm-sweep precision.
func Peak(e hwcatalog.Entry, precision string) hwcatalog.Fact[float64] {
	switch precision {
	case "fp4":
		return e.PeakFP4Tflops
	case "fp8":
		return e.PeakFP8Tflops
	case "bf16":
		return e.PeakBF16Tflops
	case "tf32":
		return e.PeakTF32Tflops
	case "fp64":
		return e.PeakFP64Tflops
	}
	return hwcatalog.Fact[float64]{}
}

// ForGEMM predicts gemm-sweep floors for part from ref, normally
// &GEMMReference. A nil ref predicts nothing (see the package rules above).
func ForGEMM(part hwcatalog.Entry, ref *Reference) GEMMResult {
	res := GEMMResult{Part: part}
	skipAll := func(format string, args ...any) GEMMResult {
		for _, prec := range GEMMPrecisions {
			res.Skipped = append(res.Skipped, Skip{Metric: prec, Reason: fmt.Sprintf(format, args...)})
		}
		return res
	}
	if part.Vendor != hwcatalog.VendorNVIDIA {
		return skipAll("gemm-sweep is a CUDA runner with no build for this vendor")
	}
	if !part.ArchTarget.Known() || !archCovered(part.ArchTarget.Value) {
		return skipAll("the gemm-sweep image has no device code for %s (it builds %s only) and refuses the part",
			orUnknown(part.ArchTarget), strings.Join(GEMMArchTargets, ", "))
	}
	switch {
	case ref == nil:
		return skipAll("no measured reference: the fixed 1024^3 problem does not scale with peak, so a spec fraction alone would fail healthy parts")
	case ref.Entry.Vendor != part.Vendor:
		return skipAll("reference %s is another vendor's part", ref.Entry.Key)
	case ref.Entry.Key == part.Key:
		return skipAll("this part is the reference and has been measured: gate it from a measured baseline, not a prediction")
	}

	for _, prec := range GEMMPrecisions {
		skip := func(format string, args ...any) {
			res.Skipped = append(res.Skipped, Skip{Metric: prec, Reason: fmt.Sprintf(format, args...)})
		}
		pf := Peak(part, prec)
		if !pf.Known() || !(pf.Value > 0) {
			skip("the catalog does not know this part's dense %s peak", prec)
			continue
		}
		rf := Peak(ref.Entry, prec)
		if !rf.Known() || !(rf.Value > 0) {
			skip("the catalog does not know the reference's dense %s peak, so its measurement cannot be scaled", prec)
			continue
		}
		got, ok := ref.Measured[prec]
		if !ok || !(got > 0) || math.IsInf(got, 0) {
			skip("the reference has no positive measured value for %s", prec)
			continue
		}
		peak, rp := pf.Value, rf.Value
		ratio := math.Min(1, peak/rp)
		expected := got * ratio
		specBound := floor2(peak * SpecFraction)
		refBound := floor2(expected * (1 - ReferenceBand))
		p := Prediction{
			Metric: MetricAchievedTflops, Peak: peak, Expected: expected,
			Bound: specBound, Method: MethodSpecFraction, Applicability: contract.Required,
		}
		if refBound < specBound {
			p.Bound, p.Method = refBound, MethodReferenceRatio
		}
		if !(p.Bound > 0) {
			skip("the predicted floor rounds to zero")
			continue
		}
		p.Basis = strings.Join([]string{
			fmt.Sprintf("%s %s: dense %s peak %s TFLOPS (%s, %s); spec-fraction floor %s",
				part.Key, part.Model, prec, fmtNum(peak), pf.Provenance, pf.Source, fmtNum(specBound)),
			fmt.Sprintf("reference %s %s measured %s TFLOPS of dense peak %s (%s); x min(1, %s/%s) = %.3f expected, less %g = %s",
				ref.Entry.Key, ref.Entry.Model, fmtNum(got), fmtNum(rp), ref.Source,
				fmtNum(peak), fmtNum(rp), expected, ReferenceBand, fmtNum(refBound)),
			fmt.Sprintf("bound %s TFLOPS by %s", fmtNum(p.Bound), p.Method),
		}, "; ")
		res.Predictions = append(res.Predictions, GEMMPrediction{Precision: prec, Prediction: p})
	}
	return res
}

func archCovered(target string) bool {
	for _, t := range GEMMArchTargets {
		if t == target {
			return true
		}
	}
	return false
}

func orUnknown(f hwcatalog.Fact[string]) string {
	if !f.Known() {
		return "an unknown target"
	}
	return f.Value
}

// floor2 rounds DOWN to hundredths, so rounding never tightens a floor and a
// sub-TFLOPS figure (FP64 on a part without FP64 tensor cores) survives.
func floor2(v float64) float64 {
	f := math.Floor(v*100) / 100
	s, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'f', 2, 64), 64)
	return s
}
