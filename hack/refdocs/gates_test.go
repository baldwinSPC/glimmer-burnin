// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog/predict"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// generatedGate is one threshold this project writes for somebody else, and the
// runner image it will be evaluated against.
type generatedGate struct {
	from   string // where the gate came from, for the message
	kind   contract.TestKind
	vendor string // "nvidia" or "amd": which of the kind's images runs it
	metric string
}

// TestEveryGeneratedGateIsPrintedByItsRunner holds every gate the project
// generates to what the runner that will be judged by it prints.
//
// An absent metric fails closed under every applicability, so a gate on a
// metric the kind's runner never prints fails every node, healthy or not. That
// happened on a 4x RTX PRO 6000 node: `burnin profile generate` gated
// clockprobe on fmaThroughputSpreadPct, clockprobe passed (CLOCKPROBE_PASS) and
// the verdict failed with "fmaThroughputSpreadPct was not reported", because
// the CUDA image named the spread but never stored the per-device figure it is
// a spread of.
//
// The gates are every one the project writes without a measurement:
//
//   - `burnin profile generate`, through its golden files, which
//     TestGeneratedProfilesMatchGolden holds byte-identical to the generator;
//   - verdict.BaselineFreeGates for every built-in kind and each of its images;
//   - `burnin predict`'s memory-bw and gemm-sweep floors for every part in the
//     hardware catalog.
//
// What a runner prints is read from its source by scanRunner, the scan that
// writes docs/reference/runners.md: a spread counts only when its runner
// stores the per-device key it is a spread of.
func TestEveryGeneratedGateIsPrintedByItsRunner(t *testing.T) {
	dirs, err := runnerDirs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, d := range dirs {
		have[d] = true
	}

	var gates []generatedGate
	gates = append(gates, goldenProfileGates(t)...)
	for _, k := range contract.BuiltInKinds {
		for _, d := range dirs {
			kind, variant := splitVariant(d)
			if kind != k {
				continue
			}
			vendor := variant
			if vendor == "" {
				vendor = "nvidia"
			}
			for _, th := range verdict.BaselineFreeGates(k) {
				gates = append(gates, generatedGate{"verdict.BaselineFreeGates", k, vendor, th.Metric})
			}
		}
	}
	for _, e := range hwcatalog.All() {
		vendor := catalogVendor(e)
		if vendor == "" {
			continue
		}
		for _, p := range predict.For(e, nil).Predictions {
			gates = append(gates, generatedGate{"burnin predict " + e.Key.String(), predict.Kind, vendor, p.Threshold().Metric})
		}
		for _, p := range predict.ForGEMM(e, &predict.GEMMReference).Predictions {
			gates = append(gates, generatedGate{"burnin predict --kind gemm-sweep " + e.Key.String(), predict.GEMMKind, vendor, p.Threshold().Metric})
		}
	}
	if len(gates) == 0 {
		t.Fatal("no generated gates found")
	}

	scans := map[string]runnerScan{}
	failed := map[string]bool{}
	for _, g := range gates {
		dir := string(g.kind)
		if g.vendor == "amd" && have[dir+"-rocm"] {
			dir += "-rocm"
		}
		if !have[dir] {
			t.Errorf("%s gates %s on %s, which has no runner directory %s", g.from, g.metric, g.kind, dir)
			continue
		}
		s, ok := scans[dir]
		if !ok {
			if s, err = scanRunner(repoRoot, dir); err != nil {
				t.Fatal(err)
			}
			scans[dir] = s
		}
		name := contract.ResolveMetric(g.metric)
		if s.metrics[name] {
			continue
		}
		msg := g.from + ": " + string(g.kind) + " gate on " + g.metric + ", which runners/" + dir + " never prints"
		if !failed[msg] {
			failed[msg] = true
			t.Error(msg + ": the gate fails closed on every node it runs on")
		}
	}
}

// goldenProfileGates reads cmd/burnin/testdata/profiles, one file per platform.
func goldenProfileGates(t *testing.T) []generatedGate {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(repoRoot, "cmd", "burnin", "testdata", "profiles", "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no generated profile goldens: %v", err)
	}
	sort.Strings(paths)
	var out []generatedGate
	for _, p := range paths {
		raw, err := os.ReadFile(p) // #nosec G304 -- a fixed glob under the repository
		if err != nil {
			t.Fatal(err)
		}
		var profiles []burninv1alpha1.BurnInProfile
		vendor := "nvidia"
		for _, doc := range strings.Split(string(raw), "\n---\n") {
			var prof burninv1alpha1.BurnInProfile
			if err := yaml.UnmarshalStrict([]byte(doc), &prof); err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			profiles = append(profiles, prof)
			for _, pt := range prof.Spec.Tests {
				if pt.Inline == nil {
					continue
				}
				if _, ok := pt.Inline.Resources.Limits["amd.com/gpu"]; ok {
					vendor = "amd"
				}
			}
		}
		for _, prof := range profiles {
			for _, pt := range prof.Spec.Tests {
				if pt.Inline == nil {
					t.Fatalf("%s/%s: a generated test is not inline", p, prof.Name)
				}
				for _, th := range pt.Inline.Thresholds {
					out = append(out, generatedGate{"burnin profile generate (" + filepath.Base(p) + ", " + prof.Name + ")", pt.Inline.Kind, vendor, th.Metric})
				}
			}
		}
	}
	return out
}

func catalogVendor(e hwcatalog.Entry) string {
	switch e.Vendor {
	case hwcatalog.VendorNVIDIA:
		return "nvidia"
	case hwcatalog.VendorAMD:
		return "amd"
	}
	return ""
}

// The scan has to see the failure this test exists for: a SpreadSpec whose
// per-device key nothing stores names a spread nobody prints.
func TestASpreadWithNoPerDeviceValueIsNotPrinted(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "runners", "clockprobe")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	src := `
  out->values["sustained_clock_pct"] = 1;
  const std::vector<devices::SpreadSpec> spreads = {
      {"sustainedClockSpreadPct", "sustained_clock_pct", /*absoluteFigure=*/false},
      {"fmaThroughputSpreadPct", "sustained_fma_throughput_tflops", /*absoluteFigure=*/true},
  };
  std::printf("sustained_fma_throughput_tflops=%.3f\n", 1.0);
`
	if err := os.WriteFile(filepath.Join(dir, "clockprobe.cu"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := scanRunner(root, "clockprobe")
	if err != nil {
		t.Fatal(err)
	}
	if !s.metrics["sustainedClockSpreadPct"] {
		t.Error("a spread whose per-device key is stored must count as printed")
	}
	if s.metrics["fmaThroughputSpreadPct"] {
		t.Error("a spread whose per-device key nothing stores must not count as printed")
	}
	if !s.metrics["sustainedFmaThroughputTflops"] {
		t.Error("the folded figure itself is printed")
	}
}

// TestEveryGeneratedMemoryStressTestJudgesHostECC holds every memory-stress
// test `burnin profile generate` writes to the gates the hand-written
// config/samples/node-acceptance.yaml carries, its DIMM ECC gate included
// (#1148).
//
// Before this, a generated memory-stress test gated memoryErrors alone. On a
// host with no EDAC memory controller (edacStatus absent) it passed, and the
// verdict never said that DIMM ECC was not judged, while the sample failed
// closed on the same host: one host, two verdicts on its memory, depending on
// where the profile came from. dimmUncorrectedDelta is omitted on such a host,
// so a RequiredIfMeasurable gate on it reads NotReported and fails; that is
// the point, and a non-ECC site drops it explicitly with --no-host-ecc.
func TestEveryGeneratedMemoryStressTestJudgesHostECC(t *testing.T) {
	sample := sampleThresholds(t, "node-acceptance.yaml", "host-memory-stress")
	hasECC := false
	for _, th := range sample {
		if th.Metric == verdict.HostECCMetric && th.Comparison == contract.EQ && th.Value == "0" {
			hasECC = true
		}
	}
	if !hasECC {
		t.Fatalf("the sample's host-memory-stress no longer gates %s Equal 0; this test compares against it", verdict.HostECCMetric)
	}

	paths, err := filepath.Glob(filepath.Join(repoRoot, "cmd", "burnin", "testdata", "profiles", "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no generated profile goldens: %v", err)
	}
	found := 0
	for _, p := range paths {
		raw, err := os.ReadFile(p) // #nosec G304 -- a fixed glob under the repository
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range strings.Split(string(raw), "\n---\n") {
			var prof burninv1alpha1.BurnInProfile
			if err := yaml.UnmarshalStrict([]byte(doc), &prof); err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			for _, pt := range prof.Spec.Tests {
				if pt.Inline == nil || pt.Inline.Kind != contract.KindMemoryStress {
					continue
				}
				found++
				if got, want := gateSet(pt.Inline.Thresholds), gateSet(sample); !equalSets(got, want) {
					t.Errorf("%s (%s): generated memory-stress gates\n  %v\nwant the sample's\n  %v",
						filepath.Base(p), prof.Name, got, want)
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("no generated profile carries a memory-stress test; nothing was checked")
	}
	// The library function the generator calls, for any other caller of it.
	if got, want := gateSet(verdict.BaselineFreeGates(contract.KindMemoryStress)), gateSet(sample); !equalSets(got, want) {
		t.Errorf("verdict.BaselineFreeGates(memory-stress) = %v, want the sample's %v", got, want)
	}
}

// sampleThresholds is the thresholds of the BurnInTest named name in
// config/samples/file.
func sampleThresholds(t *testing.T, file, name string) []contract.Threshold {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "config", "samples", file)) // #nosec G304 -- a fixed path under the repository
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var bt burninv1alpha1.BurnInTest
		if err := yaml.Unmarshal([]byte(doc), &bt); err != nil || bt.Kind != "BurnInTest" || bt.Name != name {
			continue
		}
		return bt.Spec.Thresholds
	}
	t.Fatalf("config/samples/%s has no BurnInTest %q", file, name)
	return nil
}

// gateSet renders thresholds as sorted "metric comparison value applicability"
// strings, with an empty applicability spelled Required.
func gateSet(ths []contract.Threshold) []string {
	var out []string
	for _, th := range ths {
		app := string(th.Applicability)
		if app == "" {
			app = string(contract.Required)
		}
		out = append(out, strings.Join([]string{th.Metric, string(th.Comparison), th.Value, app}, " "))
	}
	sort.Strings(out)
	return out
}

func equalSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestEveryGeneratedProfileCarriesThePCIeLinkGates holds the committed
// `burnin profile generate` goldens to the degraded-PCIe-link decision: per
// class, fail closed. Every generated profile carries a fingerprint-probe test
// gating the GPU (width only), NIC and NVMe degraded and unknown counts Equal 0,
// Required, as soon as
// fingerprint-probe has a default image. Until it has one the generator leaves
// the test out (it would stop the run at plan time asking for an image), and
// this test fails if a golden carries a fingerprint-probe test anyway, or one
// with any gate missing. cmd/burnin's test of the same name generates every
// profile as if the image were published.
func TestEveryGeneratedProfileCarriesThePCIeLinkGates(t *testing.T) {
	want := verdict.PCIeLinkGates()
	if slices.ContainsFunc(want, func(th contract.Threshold) bool { return strings.HasPrefix(th.Metric, "pcieOther") }) {
		t.Error("verdict.PCIeLinkGates gates the other class, which is reported and gated only by opt-in")
	}
	for _, class := range []string{"Gpu", "Nic", "Nvme"} {
		for _, m := range []string{"pcie" + class + "LinksDegraded", "pcie" + class + "LinksUnknown"} {
			if !slices.ContainsFunc(want, func(th contract.Threshold) bool {
				return th.Metric == m && th.Comparison == contract.EQ && th.Value == "0" &&
					th.Applicability != contract.RequiredIfMeasurable
			}) {
				t.Errorf("verdict.PCIeLinkGates does not gate %s Equal 0, Required", m)
			}
		}
	}
	_, published := runnerimages.Default(contract.KindFingerprintProbe)
	paths, err := filepath.Glob(filepath.Join(repoRoot, "cmd", "burnin", "testdata", "profiles", "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no generated profile goldens: %v", err)
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p) // #nosec G304 -- a fixed glob under the repository
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range strings.Split(string(raw), "\n---\n") {
			var prof burninv1alpha1.BurnInProfile
			if err := yaml.UnmarshalStrict([]byte(doc), &prof); err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			var probes []*burninv1alpha1.BurnInTestSpec
			for _, pt := range prof.Spec.Tests {
				if pt.Inline != nil && pt.Inline.Kind == contract.KindFingerprintProbe {
					probes = append(probes, pt.Inline)
				}
			}
			where := filepath.Base(p) + " " + prof.Name
			switch {
			case published && len(probes) == 0:
				t.Errorf("%s: fingerprint-probe has a default image and the profile carries no PCIe link gates; regenerate the goldens", where)
			case !published && len(probes) > 0:
				t.Errorf("%s: a fingerprint-probe test with no default image stops the run at plan time", where)
			}
			for _, probe := range probes {
				for _, w := range want {
					if !slices.ContainsFunc(probe.Thresholds, func(th contract.Threshold) bool {
						return th.Metric == w.Metric && th.Comparison == w.Comparison && th.Value == w.Value &&
							th.Applicability == w.Applicability
					}) {
						t.Errorf("%s: fingerprint-probe does not gate %s %s %s", where, w.Metric, w.Comparison, w.Value)
					}
				}
			}
		}
	}
}
