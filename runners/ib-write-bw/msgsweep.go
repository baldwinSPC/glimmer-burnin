// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The message-size sweep axis, shared byte-for-byte by the ib-write-bw and nccl
// runners (runners/ib-write-bw/fabric_contract_test.go holds the copies equal).
//
// A link's bandwidth-versus-message-size curve is where a marginal fabric shows
// itself, and one large-message number is the part of that curve most likely
// to look healthy (#352). So a profile may sweep sizes with the `messageBytes`
// variant axis, which the operator injects as BURNIN_VARIANT_MESSAGEBYTES — one
// byte count or a comma-separated list — and the runner reports one value per
// size under a name that carries the size:
//
//	bandwidthAt64KiBGbps   busBandwidthAt64KiBGBs   latencyAt64KiBUs
//
// Those names are registered in pkg/contract as BOUNDED families: the size must
// be a power of two from 1 B to 4 GiB, spelled one canonical way. This file
// cannot import pkg/contract (runner sources are standard-library-only so the
// image build can compile them alone), so it carries its own copy of the
// spelling and the bounds, and metricnames_test.go in each runner checks the
// copy against pkg/contract.
//
// A size outside the families is REFUSED rather than measured: a sweep cell
// labelled with a size the runner cannot name would report a number nobody
// could gate on, under a label that claims it can be.

const (
	// minSweepBytes and maxSweepBytes are pkg/contract's MinSweepMessageBytes
	// and MaxSweepMessageBytes.
	minSweepBytes int64 = 1
	maxSweepBytes int64 = 1 << 32
	// maxSweepPoints bounds one execution's sweep. Every point is a separate
	// timed measurement inside the test's one duration, and past eight the
	// points get too short to be worth the label.
	maxSweepPoints = 8
	// minShapePoints is the fewest sizes that make a curve. With one or two
	// there is no knee to find, and the summary metrics are omitted rather than
	// reported as whatever the smallest size happened to be.
	minShapePoints = 3
	// plateauBand: a point within this fraction of the sweep's best is on the
	// plateau. kneeFraction: the knee is the smallest size reaching this
	// fraction of the plateau — the half-performance message length.
	plateauBand  = 0.90
	kneeFraction = 0.50
)

// sweepAxisEnv is the variable the operator renders the messageBytes axis into.
const sweepAxisEnv = "BURNIN_VARIANT_MESSAGEBYTES"

// sizeToken spells a size the way pkg/contract's families carry it: the largest
// binary unit that divides it exactly. False for a size no family can name.
func sizeToken(bytes int64) (string, bool) {
	if bytes < minSweepBytes || bytes > maxSweepBytes || bytes&(bytes-1) != 0 {
		return "", false
	}
	switch {
	case bytes >= 1<<30:
		return strconv.FormatInt(bytes>>30, 10) + "GiB", true
	case bytes >= 1<<20:
		return strconv.FormatInt(bytes>>20, 10) + "MiB", true
	case bytes >= 1<<10:
		return strconv.FormatInt(bytes>>10, 10) + "KiB", true
	default:
		return strconv.FormatInt(bytes, 10) + "B", true
	}
}

// parseSweepSizes reads the messageBytes axis. Empty means no sweep and returns
// nil. Otherwise every entry must be a byte count with a family name, there may
// be at most maxSweepPoints of them and no repeats, and the result is sorted
// ascending.
func parseSweepSizes(v string) ([]int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	seen := map[int64]bool{}
	var sizes []int64
	for _, field := range strings.Split(v, ",") {
		field = strings.TrimSpace(field)
		n, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %q is not a byte count", sweepAxisEnv, v, field)
		}
		if _, ok := sizeToken(n); !ok {
			return nil, fmt.Errorf("%s=%q: %d is not a power of two from %d to %d bytes, so no registered "+
				"metric can carry it — refusing rather than measuring a size nothing can gate on",
				sweepAxisEnv, v, n, minSweepBytes, maxSweepBytes)
		}
		if seen[n] {
			return nil, fmt.Errorf("%s=%q: %d is listed twice", sweepAxisEnv, v, n)
		}
		seen[n] = true
		sizes = append(sizes, n)
	}
	if len(sizes) > maxSweepPoints {
		return nil, fmt.Errorf("%s=%q: %d sizes is more than the %d one execution sweeps; split the curve "+
			"across variants", sweepAxisEnv, v, len(sizes), maxSweepPoints)
	}
	sort.Slice(sizes, func(i, j int) bool { return sizes[i] < sizes[j] })
	return sizes, nil
}

// sweepPoint is one size's bandwidth.
type sweepPoint struct {
	Bytes int64
	Value float64
}

// sweepShape summarises a bandwidth curve: the plateau is the mean of every
// point within plateauBand of the best, and the knee is the smallest size whose
// value reached kneeFraction of the plateau. ok is false for fewer than
// minShapePoints points or a curve that carried no traffic at all — no shape
// is reported rather than a fabricated one.
func sweepShape(points []sweepPoint) (plateau float64, knee int64, ok bool) {
	if len(points) < minShapePoints {
		return 0, 0, false
	}
	ps := append([]sweepPoint(nil), points...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Bytes < ps[j].Bytes })
	best := 0.0
	for _, p := range ps {
		if p.Value > best {
			best = p.Value
		}
	}
	if best <= 0 {
		return 0, 0, false
	}
	sum, n := 0.0, 0
	for _, p := range ps {
		if p.Value >= plateauBand*best {
			sum += p.Value
			n++
		}
	}
	plateau = sum / float64(n)
	for _, p := range ps {
		if p.Value >= kneeFraction*plateau {
			return plateau, p.Bytes, true
		}
	}
	// Unreachable: the best point is on the plateau and is at least the
	// plateau's mean, so it always reaches half of it.
	return plateau, ps[len(ps)-1].Bytes, true
}
