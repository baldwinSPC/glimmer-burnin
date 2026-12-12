// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

// latHist is a two-tier latency histogram with bounded memory.
//
//	0 .. fineMaxUs                  1 µs buckets
//	fineMaxUs .. coarseMaxUs        100 µs buckets
//	beyond coarseMaxUs              not bucketed; only the slowest sample is kept
//
// The first version stopped at 20 ms and dropped anything slower into one
// overflow count, so a drive whose 99th percentile was 30 ms reported NO p99 —
// and a ceiling gate on a metric that is not reported fails as "not reported",
// which hides the very number the gate was written to read. The coarse tier
// keeps the tail measurable to two seconds for about 20,000 more buckets per
// worker.
//
// A percentile that lands in the coarse tier is reported as the bucket's UPPER
// edge, and one past coarseMaxUs as the slowest read seen. Both can only
// overstate the latency, which is the safe direction for a ceiling gate, and
// neither understates a tail the way clamping to the histogram's range would.
const (
	fineMaxUs    = 20000
	coarseStepUs = 100
	coarseMaxUs  = 2000000
)

type latHist struct {
	fine     []uint64
	coarse   []uint64
	overflow uint64
	maxUs    int64
}

func newLatHist() latHist {
	return latHist{
		fine:   make([]uint64, fineMaxUs+1),
		coarse: make([]uint64, (coarseMaxUs-fineMaxUs)/coarseStepUs),
	}
}

func (h *latHist) record(us int64) {
	if us < 0 {
		us = 0
	}
	if us > h.maxUs {
		h.maxUs = us
	}
	switch {
	case us <= fineMaxUs:
		h.fine[us]++
	case us <= coarseMaxUs:
		h.coarse[(us-fineMaxUs-1)/coarseStepUs]++
	default:
		h.overflow++
	}
}

func (h *latHist) merge(o latHist) {
	for i, c := range o.fine {
		h.fine[i] += c
	}
	for i, c := range o.coarse {
		h.coarse[i] += c
	}
	h.overflow += o.overflow
	if o.maxUs > h.maxUs {
		h.maxUs = o.maxUs
	}
}

func (h latHist) total() uint64 {
	t := h.overflow
	for _, c := range h.fine {
		t += c
	}
	for _, c := range h.coarse {
		t += c
	}
	return t
}

// quantile returns the q'th quantile (0 < q < 1) in microseconds. ok is false
// when nothing was recorded.
func (h latHist) quantile(q float64) (float64, bool) {
	total := h.total()
	if total == 0 {
		return 0, false
	}
	want := uint64(float64(total)*q + 0.5)
	if want == 0 {
		want = 1
	}
	var cum uint64
	for us, c := range h.fine {
		cum += c
		if cum >= want {
			return float64(us), true
		}
	}
	for i, c := range h.coarse {
		cum += c
		if cum >= want {
			return float64(fineMaxUs + (i+1)*coarseStepUs), true
		}
	}
	return float64(h.maxUs), true
}
