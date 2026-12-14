// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package predict

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

func mustLookup(t *testing.T, vendor, device uint16) hwcatalog.Entry {
	t.Helper()
	e, ok := hwcatalog.Lookup(vendor, device)
	if !ok {
		t.Fatalf("%04x:%04x is not in the catalog", vendor, device)
	}
	return e
}

func byMetric(r Result) map[string]Prediction {
	out := map[string]Prediction{}
	for _, p := range r.Predictions {
		out[p.Metric] = p
	}
	return out
}

func skipped(r Result, metric string) (string, bool) {
	for _, s := range r.Skipped {
		if s.Metric == metric {
			return s.Reason, true
		}
	}
	return "", false
}

// Known answers from the catalog's own figures. H100 SXM: PCIe Gen5 x16 is 64
// GB/s per direction, floor 32; NVLink 900 GB/s bidirectional through NVSwitch
// is 450 per direction, floor 225. These agree with the hand-written predicted
// profiles for HGX H100.
func TestH100KnownAnswers(t *testing.T) {
	r := For(mustLookup(t, hwcatalog.VendorNVIDIA, 0x2330), nil)
	got := byMetric(r)
	want := map[string]struct {
		peak, bound float64
		app         contract.Applicability
	}{
		MetricHostToDevice: {64, 32, contract.Required},
		MetricDeviceToHost: {64, 32, contract.Required},
		MetricPeerRead:     {450, 225, contract.RequiredIfMeasurable},
		MetricPeerWrite:    {450, 225, contract.RequiredIfMeasurable},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d predictions %v, want %d", len(got), r.Predictions, len(want))
	}
	for m, w := range want {
		p, ok := got[m]
		if !ok {
			t.Errorf("%s: not predicted", m)
			continue
		}
		if p.Peak != w.peak || p.Bound != w.bound || p.Applicability != w.app || p.Method != MethodSpecFraction {
			t.Errorf("%s: got peak %g bound %g %s %s, want peak %g bound %g %s spec-fraction",
				m, p.Peak, p.Bound, p.Applicability, p.Method, w.peak, w.bound, w.app)
		}
	}
	// The NVIDIA memory-bw runner has no device-memory triad, so a floor on
	// memoryBandwidthGBs would fail every node: it must be skipped, with why.
	if why, ok := skipped(r, MetricMemoryBandwidth); !ok || !strings.Contains(why, "does not report") {
		t.Errorf("memoryBandwidthGBs on NVIDIA: skipped=%v reason %q", ok, why)
	}
}

func TestMI300XKnownAnswers(t *testing.T) {
	r := For(mustLookup(t, hwcatalog.VendorAMD, 0x74a1), nil)
	got := byMetric(r)
	if p := got[MetricMemoryBandwidth]; p.Bound != 2650 || p.Peak != 5300 {
		t.Errorf("memoryBandwidthGBs: got %+v, want peak 5300 bound 2650", p)
	}
	if p := got[MetricHostToDevice]; p.Bound != 32 {
		t.Errorf("hostToDeviceBandwidthGBs: got %+v, want bound 32", p)
	}
	// memory-bw-rocm reports the worst peer cell (#667). A UBB is a full mesh
	// with one 128 GB/s (bidirectional) link per pair, so the worst pair's
	// peak is 64 GB/s per direction and the floor half that: the same 32 GB/s
	// the runner's own per-link floor (peer_matrix.h) applies to every cell.
	for _, m := range []string{MetricPeerRead, MetricPeerWrite} {
		p, ok := got[m]
		if !ok {
			t.Errorf("%s not predicted on MI300X", m)
			continue
		}
		if p.Peak != 64 || p.Bound != 32 || p.Applicability != contract.RequiredIfMeasurable {
			t.Errorf("%s: got %+v, want peak 64 bound 32 RequiredIfMeasurable", m, p)
		}
	}
}

func TestMI355XPeerFloorMatchesTheRunner(t *testing.T) {
	got := byMetric(For(mustLookup(t, hwcatalog.VendorAMD, 0x75a3), nil))
	// 7 x 144 GB/s links (MI355X brochure): 72 per direction, floor 36.
	for _, m := range []string{MetricPeerRead, MetricPeerWrite} {
		if p := got[m]; p.Peak != 72 || p.Bound != 36 {
			t.Errorf("%s: got %+v, want peak 72 bound 36", m, p)
		}
	}
}

// GB10 has no host PCIe link and no GPU interconnect in the catalog, and its
// runner has no device-memory triad. Nothing is predicted, and nothing is
// guessed: every metric says why.
func TestUnknownFactsAreNotPredicted(t *testing.T) {
	r := For(mustLookup(t, hwcatalog.VendorNVIDIA, 0x2e12), nil)
	if len(r.Predictions) != 0 {
		t.Fatalf("GB10: predicted %v from facts the catalog does not know", r.Predictions)
	}
	for _, m := range []string{MetricMemoryBandwidth, MetricHostToDevice, MetricDeviceToHost, MetricPeerRead, MetricPeerWrite} {
		if why, ok := skipped(r, m); !ok || why == "" {
			t.Errorf("%s: no reason given for leaving it ungated", m)
		}
	}
}

// A reference whose efficiency is LOW loosens the floor: MI300X measured at
// 3000 of 5300 is an efficiency of 0.566; scaled onto MI325X's 6000 that is
// 3396.2, less 30% is 2377.4, floored to 2377 — below the 3000 spec-fraction.
func TestReferenceLoosens(t *testing.T) {
	ref := &Reference{
		Entry:    mustLookup(t, hwcatalog.VendorAMD, 0x74a1),
		Measured: map[string]float64{MetricMemoryBandwidth: 3000},
		Source:   "baseline amd-mi300x-x8 r0001",
	}
	p := byMetric(For(mustLookup(t, hwcatalog.VendorAMD, 0x74a5), ref))[MetricMemoryBandwidth]
	if p.Bound != 2377 || p.Method != MethodReferenceRatio {
		t.Fatalf("got bound %g by %s, want 2377 by reference-ratio", p.Bound, p.Method)
	}
	if math.Abs(p.Expected-3000.0/5300*6000) > 1e-9 {
		t.Errorf("expected %g, want the reference-scaled value", p.Expected)
	}
	if !strings.Contains(p.Basis, ref.Source) {
		t.Errorf("basis %q does not name the reference's source", p.Basis)
	}
}

// A reference that did WELL must not raise the bar on a part it never ran on.
func TestReferenceNeverTightens(t *testing.T) {
	ref := &Reference{
		Entry:    mustLookup(t, hwcatalog.VendorAMD, 0x74a1),
		Measured: map[string]float64{MetricMemoryBandwidth: 5000, MetricHostToDevice: 63},
	}
	got := byMetric(For(mustLookup(t, hwcatalog.VendorAMD, 0x74a5), ref))
	if p := got[MetricMemoryBandwidth]; p.Bound != 3000 || p.Method != MethodSpecFraction {
		t.Errorf("memoryBandwidthGBs: got bound %g by %s, want 3000 by spec-fraction", p.Bound, p.Method)
	}
	if p := got[MetricHostToDevice]; p.Bound != 32 {
		t.Errorf("hostToDeviceBandwidthGBs: got bound %g, want 32", p.Bound)
	}
}

func TestReferenceFromAnotherVendorIsIgnored(t *testing.T) {
	ref := &Reference{
		Entry:    mustLookup(t, hwcatalog.VendorNVIDIA, 0x2330),
		Measured: map[string]float64{MetricHostToDevice: 10},
	}
	p := byMetric(For(mustLookup(t, hwcatalog.VendorAMD, 0x74a1), ref))[MetricHostToDevice]
	if p.Bound != 32 || p.Method != MethodSpecFraction || !strings.Contains(p.Basis, "different vendor") {
		t.Errorf("got %+v, want the spec-fraction bound and a note that the reference was not used", p)
	}
}

// The rules over the whole catalog, with and without a reference: every bound
// is a finite floor no higher than SpecFraction of its peak, every predicted
// metric is one its vendor's runner reports, and every threshold is marked
// predicted and passes the authoring linter clean.
func TestEveryPredictionObeysTheRules(t *testing.T) {
	for _, part := range hwcatalog.All() {
		for _, ref := range []*Reference{nil, {Entry: part, Measured: map[string]float64{
			MetricMemoryBandwidth: 1, MetricHostToDevice: 1, MetricDeviceToHost: 1e9, MetricPeerRead: 1, MetricPeerWrite: 1e9,
		}}} {
			r := For(part, ref)
			for _, p := range r.Predictions {
				if !(p.Bound >= 0) || math.IsInf(p.Bound, 0) || p.Bound > p.Peak*SpecFraction {
					t.Errorf("%s %s: bound %g is not within [0, %g x peak %g]", part.Key, p.Metric, p.Bound, SpecFraction, p.Peak)
				}
				if !emits(part.Vendor, p.Metric) {
					t.Errorf("%s %s: predicted, but the runner does not report it", part.Key, p.Metric)
				}
				if p.Basis == "" {
					t.Errorf("%s %s: no basis", part.Key, p.Metric)
				}
			}
			ths := r.Thresholds()
			for _, th := range ths {
				if th.Provenance != contract.ProvenancePredicted || th.Comparison != contract.GTE {
					t.Errorf("%s %s: got provenance %q comparison %s", part.Key, th.Metric, th.Provenance, th.Comparison)
				}
			}
			if probs := verdict.ValidateThresholdsForKind(Kind, ths); len(probs) != 0 {
				t.Errorf("%s: predicted thresholds do not lint clean: %v", part.Key, probs)
			}
		}
	}
}

// RunnerEmits is a claim about two C++ sources; hold it to them. Every metric
// listed for a vendor must appear as its runner's key in that runner's source.
func TestRunnerEmitsMatchesTheRunnerSources(t *testing.T) {
	// A key is emitted either as a values-map key ("key") or straight from a
	// printf format ("key=...", as memory-bw-rocm prints its peer summary).
	keys := map[string]string{
		MetricMemoryBandwidth: "memory_bandwidth_gbs",
		MetricHostToDevice:    "h2d_bandwidth_gbs",
		MetricDeviceToHost:    "d2h_bandwidth_gbs",
		MetricPeerRead:        "peer_read_bandwidth_gbs",
		MetricPeerWrite:       "peer_write_bandwidth_gbs",
	}
	srcs := map[uint16]string{
		hwcatalog.VendorNVIDIA: "memory-bw/memory_bw.cc",
		hwcatalog.VendorAMD:    "memory-bw-rocm/memory_bw_rocm.cc",
	}
	for vendor, rel := range srcs {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "runners", rel))
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		for _, m := range RunnerEmits[vendor] {
			if !strings.Contains(src, `"`+keys[m]+`"`) && !strings.Contains(src, `"`+keys[m]+`=`) {
				t.Errorf("%s: RunnerEmits lists %s but the source has no %s", rel, m, keys[m])
			}
		}
	}
	// The NVIDIA runner's only triad is over managed memory; if it ever gains a
	// device-memory triad, add memoryBandwidthGBs to its list.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "runners", srcs[hwcatalog.VendorNVIDIA]))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"memory_bandwidth_gbs"`) {
		t.Error("memory_bw.cc now reports memory_bandwidth_gbs: add MetricMemoryBandwidth to RunnerEmits for NVIDIA")
	}
}
