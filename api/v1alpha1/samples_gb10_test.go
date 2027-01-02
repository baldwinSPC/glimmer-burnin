// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package v1alpha1_test

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

// gb10GemmRuns is the #353 / #1317 calibration behind config/samples/measured-gb10.yaml:
// gemm-sweep achievedTflops, five runs per cell on each of two GB10 nodes
// (node-a, node-b), 1 Jan 2027. The sample's header carries the method and
// the node fingerprints.
var gb10GemmRuns = map[string][2][]float64{
	"fp4": {
		{89.6157, 93.0108, 91.3391, 92.986, 95.8179},
		{126.935, 133.197, 131.685, 136.931, 128.934},
	},
	"fp8": {
		{95.4417, 94.8417, 95.6564, 93.9359, 95.5062},
		{95.0906, 96.492, 96.3268, 95.8986, 95.4935},
	},
	"bf16": {
		{65.7479, 65.7778, 65.4794, 67.2531, 65.6008},
		{64.5864, 68.3267, 65.2797, 65.4442, 66.8469},
	},
	"tf32": {
		{39.3263, 38.4093, 35.8538, 40.7386, 38.8991},
		{40.0103, 41.2341, 40.5836, 40.3615, 39.8925},
	},
	"fp64": {
		{0.483339, 0.483258, 0.483246, 0.483248, 0.48326},
		{0.482284, 0.482222, 0.482092, 0.482358, 0.482178},
	},
}

// gb10CalibratedFloor is `burnin calibrate`'s floor rule (cmd/burnin/calibrate.go):
// p5 - max(3 * 1.4826 * MAD, 0.02 * |median|), never below zero, rounded down
// to four significant figures.
func gb10CalibratedFloor(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	med := stats.Median(v)
	b := stats.Quantile7(s, 0.05) - math.Max(3*stats.MADToSigma*stats.MAD(v), 0.02*math.Abs(med))
	if b < 0 {
		b = 0
	}
	scale := math.Pow(10, 3-math.Floor(math.Log10(math.Abs(b))))
	f, _ := strconv.ParseFloat(strconv.FormatFloat(math.Floor(b*scale)/scale, 'g', 4, 64), 64)
	return f
}

// TestMeasuredGB10GemmFloorsComeFromTheLowerNode pins the #353 rule: every
// gemm-sweep cell in measured-gb10.yaml has an achievedTflops floor, and it is
// the LOWER node's calibrated floor. It is never one node's median, and it
// never sits above a run either node actually measured.
func TestMeasuredGB10GemmFloorsComeFromTheLowerNode(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := burninv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme, scheme,
		json.SerializerOptions{Yaml: true, Strict: true})
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "measured-gb10.yaml"))
	if err != nil {
		t.Fatalf("the measured GB10 floors are not pinned: %v", err)
	}
	var prof *burninv1alpha1.BurnInProfile
	var test *burninv1alpha1.BurnInTest
	for _, doc := range splitYAMLDocuments(string(raw)) {
		obj, _, err := decoder.Decode([]byte(doc), nil, nil)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		switch o := obj.(type) {
		case *burninv1alpha1.BurnInProfile:
			prof = o
		case *burninv1alpha1.BurnInTest:
			test = o
		}
	}
	if prof == nil || test == nil || test.Spec.Kind != "gemm-sweep" || test.Spec.DurationSeconds != 60 {
		t.Fatalf("want one gemm-sweep BurnInTest at the measured 60 s and one profile; got test %+v", test)
	}
	seen := map[string]bool{}
	for _, pt := range prof.Spec.Tests {
		for _, v := range pt.Variants {
			p := v.Axes["precision"]
			runs, ok := gb10GemmRuns[p]
			if !ok {
				t.Errorf("variant %q: precision %q has no measurement", v.Name, p)
				continue
			}
			seen[p] = true
			want := math.Min(gb10CalibratedFloor(runs[0]), gb10CalibratedFloor(runs[1]))
			var got []float64
			for _, th := range v.Thresholds {
				if th.Metric == "achievedTflops" && th.Comparison == "GreaterThanOrEqual" {
					f, err := strconv.ParseFloat(th.Value, 64)
					if err != nil {
						t.Fatalf("variant %q: %v", v.Name, err)
					}
					got = append(got, f)
				}
			}
			if len(got) != 1 || got[0] != want {
				t.Errorf("variant %q: achievedTflops floors %v, want exactly the lower node's calibrated floor %g", v.Name, got, want)
				continue
			}
			for n, r := range runs {
				for _, x := range r {
					if x < got[0] {
						t.Errorf("variant %q: floor %g fails a measured run on node %d (%g)", v.Name, got[0], n, x)
					}
				}
			}
		}
	}
	for p := range gb10GemmRuns {
		if !seen[p] {
			t.Errorf("precision %q was measured but has no variant", p)
		}
	}
}
