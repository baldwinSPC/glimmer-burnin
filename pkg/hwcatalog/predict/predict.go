// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package predict derives PREDICTED thresholds for a part nobody has measured
// yet, from what the hardware catalog says about it (#767).
//
// A first run on new hardware otherwise has no floor at all, or one written for
// a different part. This package writes the floor from specifications, marks
// it `provenance: predicted`, and makes it deliberately loose, so that it
// catches a part that is badly broken (a host link that trained at Gen4 or x8,
// a memory subsystem running at a fraction of its rating, a dead NVLink)
// without failing a healthy part whose real efficiency nobody knows yet.
//
// THE RULES, none of which may be relaxed:
//
//   - A prediction is a FLOOR at most SpecFraction of the vendor's peak, per
//     direction. A datasheet figure is a peak under the vendor's conditions and
//     is never itself a threshold (pkg/hwcatalog's own rule).
//   - A measured REFERENCE part may LOOSEN a prediction and never tighten it.
//     Its efficiency (measured / its own spec) scaled onto the target's spec,
//     less ReferenceBand, is used only when it is below the spec-fraction floor:
//     the bound written is the lower of the two. A reference that achieved
//     unusually well on its own hardware must not raise the bar on a part it
//     never ran on.
//   - A value the catalog does not KNOW is not predicted. No fallback to a
//     family, a neighbour or a typical figure; the metric is left ungated and
//     Skipped says why.
//   - A prediction is REPLACED by a measured baseline, never tightened in
//     place. Nothing here takes a measurement of the target part as input.
//
// Every bound is written as a GreaterThanOrEqual floor. Counts (deviceCount)
// and zero counters are facts, not predictions, and are not produced here.
package predict

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
)

const (
	// SpecFraction is the highest fraction of a vendor peak a predicted floor
	// may be. Half: a healthy part reaches well above it on every catalogued
	// figure, and a link that trained at half width or one generation down
	// falls to it.
	SpecFraction = 0.5
	// ReferenceBand is the uncertainty applied to a reference-scaled value: the
	// floor is that value less 30%. Efficiency does not transfer exactly
	// between parts, even of one vendor.
	ReferenceBand = 0.3
)

// The metrics predicted here, all emitted by the memory-bw runners.
const (
	MetricMemoryBandwidth = "memoryBandwidthGBs"
	MetricHostToDevice    = "hostToDeviceBandwidthGBs"
	MetricDeviceToHost    = "deviceToHostBandwidthGBs"
	MetricPeerRead        = "peerReadBandwidthGBs"
	MetricPeerWrite       = "peerWriteBandwidthGBs"
)

// Kind is the test kind whose runner emits every metric predicted here.
const Kind = contract.TestKind("memory-bw")

// Method says how a bound was reached.
type Method string

const (
	// MethodSpecFraction is SpecFraction of the target's own peak.
	MethodSpecFraction Method = "spec-fraction"
	// MethodReferenceRatio is a measured reference part's efficiency, scaled
	// onto the target's peak, less ReferenceBand. Chosen only when it is the
	// looser of the two.
	MethodReferenceRatio Method = "reference-ratio"
)

// Reference is a part that HAS been measured: its catalog entry and a healthy
// measured value per metric (a median over repeated runs, typically).
type Reference struct {
	Entry hwcatalog.Entry
	// Measured maps a metric this package predicts to its measured value on the
	// reference part.
	Measured map[string]float64
	// Source names where the measurements came from (a baseline key, a results
	// directory). It is copied into every basis that uses it.
	Source string
}

// Prediction is one predicted floor with the band it was derived from.
type Prediction struct {
	Metric string
	// Peak is the vendor figure for this metric on the target, per direction.
	Peak float64
	// Expected is the value a healthy part is expected to reach: the
	// reference-scaled value when a reference measured this metric, else Peak.
	// The uncertainty band is [Bound, Expected].
	Expected float64
	// Bound is the floor written into the threshold, rounded DOWN to a whole
	// GB/s so rounding never tightens it.
	Bound float64
	// Method is how Bound was reached.
	Method Method
	// Applicability is RequiredIfMeasurable for the peer matrix, which is n/a
	// on a node with one accelerator; Required otherwise.
	Applicability contract.Applicability
	// Basis is the arithmetic and the sources, in words.
	Basis string
}

// Threshold renders the prediction as a gate marked predicted.
func (p Prediction) Threshold() contract.Threshold {
	return contract.Threshold{
		Metric:        p.Metric,
		Comparison:    contract.GTE,
		Value:         strconv.FormatFloat(p.Bound, 'f', -1, 64),
		Applicability: p.Applicability,
		Provenance:    contract.ProvenancePredicted,
	}
}

// Skip is a metric that was not predicted, and why.
type Skip struct {
	Metric string
	Reason string
}

// Result is every prediction for one part, and every metric left ungated.
type Result struct {
	Part        hwcatalog.Entry
	Predictions []Prediction
	Skipped     []Skip
}

// Thresholds renders every prediction, in a fixed order.
func (r Result) Thresholds() []contract.Threshold {
	out := make([]contract.Threshold, 0, len(r.Predictions))
	for _, p := range r.Predictions {
		out = append(out, p.Threshold())
	}
	return out
}

// RunnerEmits is which predicted metrics each vendor's memory-bw runner
// actually reports. A predicted gate on a metric the runner never emits is not
// a loose floor: it fails closed on every node, healthy or not. Held to the
// runner sources by TestRunnerEmitsMatchesTheRunnerSources.
//
//   - runners/memory-bw (NVIDIA, nvbandwidth) reports the copy and peer cases
//     and no device-memory triad: its only triad is over managed memory.
//   - runners/memory-bw-rocm (AMD) reports the triad, the copy cases and,
//     with two or more devices, the worst cell of its all-pairs hipMemcpyPeer
//     matrix as peer_read/peer_write_bandwidth_gbs (#667). One device, or no
//     pair with peer access, declares the peer keys n/a, which is why the
//     peer floors are RequiredIfMeasurable.
var RunnerEmits = map[uint16][]string{
	hwcatalog.VendorNVIDIA: {MetricHostToDevice, MetricDeviceToHost, MetricPeerRead, MetricPeerWrite},
	hwcatalog.VendorAMD:    {MetricMemoryBandwidth, MetricHostToDevice, MetricDeviceToHost, MetricPeerRead, MetricPeerWrite},
}

func emits(vendor uint16, metric string) bool {
	for _, m := range RunnerEmits[vendor] {
		if m == metric {
			return true
		}
	}
	return false
}

// pcieLaneGBs is the per-lane, per-direction rate vendors use for each PCIe
// generation, as the rounded figures their datasheets state (Gen5 x16 = 128
// GB/s bidirectional = 64 per direction). Gen6 and up are absent on purpose:
// no catalogued part has one, and an unlisted generation is not guessed at.
var pcieLaneGBs = map[int]float64{3: 1, 4: 2, 5: 4}

// For predicts every metric the catalog supports for part. ref may be nil.
func For(part hwcatalog.Entry, ref *Reference) Result {
	res := Result{Part: part}
	skip := func(metric, format string, args ...any) {
		res.Skipped = append(res.Skipped, Skip{Metric: metric, Reason: fmt.Sprintf(format, args...)})
	}
	add := func(metric string, peak float64, peakBasis string, refPeak func(hwcatalog.Entry) (float64, bool), app contract.Applicability) {
		if !emits(part.Vendor, metric) {
			skip(metric, "the %s runner for this vendor does not report it, so a gate would fail every node", Kind)
			return
		}
		p := Prediction{
			Metric: metric, Peak: peak, Expected: peak, Method: MethodSpecFraction,
			Bound: math.Floor(peak * SpecFraction), Applicability: app,
		}
		basis := []string{fmt.Sprintf("%s %s: peak %s GB/s (%s); floor = %g x peak",
			part.Key, part.Model, fmtNum(peak), peakBasis, SpecFraction)}
		if ref != nil {
			if got, ok := ref.Measured[metric]; ok {
				rp, known := refPeak(ref.Entry)
				switch {
				case ref.Entry.Vendor != part.Vendor:
					basis = append(basis, fmt.Sprintf("reference %s not used: a different vendor's efficiency does not transfer", ref.Entry.Key))
				case !known || rp <= 0:
					basis = append(basis, fmt.Sprintf("reference %s not used: the catalog has no peak for it", ref.Entry.Key))
				case got <= 0 || math.IsNaN(got) || math.IsInf(got, 0):
					basis = append(basis, fmt.Sprintf("reference %s not used: measured value %g is not a positive number", ref.Entry.Key, got))
				default:
					eff := got / rp
					scaled := eff * peak
					p.Expected = scaled
					rb := math.Floor(scaled * (1 - ReferenceBand))
					basis = append(basis, fmt.Sprintf(
						"reference %s %s measured %s of peak %s GB/s (efficiency %.3f, %s); scaled %.1f GB/s, less %g = %s",
						ref.Entry.Key, ref.Entry.Model, fmtNum(got), fmtNum(rp), eff, ref.Source,
						scaled, ReferenceBand, fmtNum(rb)))
					if rb < p.Bound {
						p.Bound, p.Method = rb, MethodReferenceRatio
					}
				}
			}
		}
		basis = append(basis, fmt.Sprintf("bound %s GB/s by %s", fmtNum(p.Bound), p.Method))
		p.Basis = strings.Join(basis, "; ")
		res.Predictions = append(res.Predictions, p)
	}

	// Device memory bandwidth, from the memory specification.
	if bw, ok := known(part.MemoryBandwidthGBps); ok && bw > 0 {
		add(MetricMemoryBandwidth, float64(bw), part.MemoryBandwidthGBps.Source, memPeak, contract.Required)
	} else {
		skip(MetricMemoryBandwidth, "the catalog does not know the memory bandwidth")
	}

	// Host link, per direction, from its generation and width.
	if h, basis, ok := hostPeak(part); ok {
		add(MetricHostToDevice, h, basis, hostPeakOK, contract.Required)
		add(MetricDeviceToHost, h, basis, hostPeakOK, contract.Required)
	} else {
		skip(MetricHostToDevice, "%s", basis)
		skip(MetricDeviceToHost, "%s", basis)
	}

	// Worst peer cell, per direction, from link count and rate.
	if pp, basis, ok := peerPeak(part); ok {
		add(MetricPeerRead, pp, basis, peerPeakOK, contract.RequiredIfMeasurable)
		add(MetricPeerWrite, pp, basis, peerPeakOK, contract.RequiredIfMeasurable)
	} else {
		skip(MetricPeerRead, "%s", basis)
		skip(MetricPeerWrite, "%s", basis)
	}
	return res
}

func known(f hwcatalog.Fact[int]) (int, bool) { return f.Value, f.Known() }

func memPeak(e hwcatalog.Entry) (float64, bool) {
	v, ok := known(e.MemoryBandwidthGBps)
	return float64(v), ok && v > 0
}

func hostPeakOK(e hwcatalog.Entry) (float64, bool) {
	v, _, ok := hostPeak(e)
	return v, ok
}

func peerPeakOK(e hwcatalog.Entry) (float64, bool) {
	v, _, ok := peerPeak(e)
	return v, ok
}

// hostPeak is the host link's per-direction rate. On failure the string says
// why nothing was predicted.
func hostPeak(e hwcatalog.Entry) (float64, string, bool) {
	gen, gok := known(e.PCIeGen)
	width, wok := known(e.PCIeWidth)
	if !gok || !wok || width <= 0 {
		return 0, "the catalog does not know the host link's PCIe generation and width", false
	}
	lane, ok := pcieLaneGBs[gen]
	if !ok {
		return 0, fmt.Sprintf("PCIe Gen%d has no per-lane rate here", gen), false
	}
	return lane * float64(width), fmt.Sprintf("PCIe Gen%d x%d at %g GB/s per lane per direction", gen, width, lane), true
}

// peerPeak is the per-direction rate of the WORST peer pair, which is what
// peerRead/WriteBandwidthGBs measure. It depends on topology, and only the two
// the catalog states are predicted:
//
//   - NVLink on a multi-GPU platform goes through NVSwitch, so any one peer
//     can be reached at the GPU's whole aggregate: half of it per direction.
//   - Infinity Fabric on a UBB is a full mesh with ONE link per peer pair, so
//     the worst pair gets one link: half its rate per direction.
//
// Anything else (no interconnect, an unknown one, one GPU per node) is not
// predicted.
func peerPeak(e hwcatalog.Entry) (float64, string, bool) {
	gpus, ok := known(e.Platform.GPUsPerNode)
	if !ok || gpus < 2 {
		return 0, "the catalog does not state a multi-GPU reference platform, so there is no peer path to predict", false
	}
	ic := e.Interconnect
	if !ic.Known() {
		return 0, "the catalog does not know the GPU interconnect", false
	}
	switch {
	case strings.HasPrefix(ic.Value, "NVLink"):
		agg, ok := known(e.AggregateLinkGBps)
		if !ok || agg <= 0 {
			return 0, "the catalog does not know the NVLink aggregate bandwidth", false
		}
		return float64(agg) / 2, fmt.Sprintf("%s through NVSwitch, %d GB/s bidirectional aggregate, halved per direction", ic.Value, agg), true
	case ic.Value == "Infinity Fabric":
		rate, ok := known(e.LinkRateGBps)
		if !ok || rate <= 0 {
			return 0, "the catalog does not know the Infinity Fabric link rate", false
		}
		return float64(rate) / 2, fmt.Sprintf("Infinity Fabric full mesh, one %d GB/s bidirectional link per peer pair, halved per direction", rate), true
	default:
		return 0, fmt.Sprintf("interconnect %q has no stated peer topology here", ic.Value), false
	}
}

func fmtNum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
