// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The message-size sweep axis (#352). These tests are the only check that
// msgsweep.go's copy of the size spelling agrees with pkg/contract's families:
// the runner cannot import pkg/contract, and a disagreement would emit names
// nothing has registered, which a gate fails closed on for every healthy link.

func TestSweepBoundsAndSpellingMatchTheContract(t *testing.T) {
	if minSweepBytes != contract.MinSweepMessageBytes || maxSweepBytes != contract.MaxSweepMessageBytes {
		t.Fatalf("msgsweep.go bounds [%d, %d] differ from pkg/contract's [%d, %d]",
			minSweepBytes, maxSweepBytes, contract.MinSweepMessageBytes, contract.MaxSweepMessageBytes)
	}
	for _, b := range []int64{-1, 0, 1, 2, 3, 8, 1000, 1024, 1536, 65536, 1 << 20, 3 << 20, 1 << 30, 4 << 30, 8 << 30} {
		got, gotOK := sizeToken(b)
		want, wantOK := contract.MessageSizeToken(b)
		if got != want || gotOK != wantOK {
			t.Errorf("sizeToken(%d) = %q, %v; pkg/contract says %q, %v", b, got, gotOK, want, wantOK)
		}
	}
}

func TestParseSweepSizes(t *testing.T) {
	got, err := parseSweepSizes("")
	if err != nil || got != nil {
		t.Fatalf("an unset axis is no sweep, got %v, %v", got, err)
	}
	got, err = parseSweepSizes(" 1048576, 4096,65536 ")
	if err != nil {
		t.Fatalf("parseSweepSizes: %v", err)
	}
	if want := []int64{4096, 65536, 1048576}; !reflect.DeepEqual(got, want) {
		t.Errorf("sizes = %v, want %v ascending", got, want)
	}
	for _, bad := range []string{"64KiB", "4096,abc", "0", "-4096", "1000", "4096,4096", "8589934592",
		"1,2,4,8,16,32,64,128,256"} {
		if got, err := parseSweepSizes(bad); err == nil {
			t.Errorf("parseSweepSizes(%q) = %v with no error; a size nothing can name must be refused", bad, got)
		} else if !strings.Contains(err.Error(), sweepAxisEnv) {
			t.Errorf("the refusal of %q does not name the axis: %v", bad, err)
		}
	}
}

func TestTheSweepAxisAndTheFixedSizeAreNotBothAllowed(t *testing.T) {
	t.Setenv(sweepAxisEnv, "4096,65536")
	t.Setenv("BURNIN_MESSAGE_BYTES", "1048576")
	if _, err := sweepFromEnv(); err == nil {
		t.Fatal("both sources of the message size were accepted; the cell's label could disagree with its measurement")
	}
	t.Setenv("BURNIN_MESSAGE_BYTES", "")
	if got, err := sweepFromEnv(); err != nil || len(got) != 2 {
		t.Fatalf("sweepFromEnv = %v, %v", got, err)
	}
}

// A sweep gives up queue pairs, never message size: a shrunk point would be
// reported under the size it was labelled with, not the one it ran at.
func TestFitSweepNeverShrinksTheMessage(t *testing.T) {
	const largest = 8 << 20
	if q, notes, ok := fitSweep(largest, 4, memlockUnlimited); !ok || q != 4 || notes != nil {
		t.Errorf("unlimited: q=%d notes=%v ok=%v", q, notes, ok)
	}
	q, notes, ok := fitSweep(largest, 4, pinnedBytes(largest, 1))
	if !ok || q != 1 || len(notes) != 1 {
		t.Errorf("a budget for one QP: q=%d notes=%v ok=%v, want q=1 with a note", q, notes, ok)
	}
	if _, _, ok := fitSweep(largest, 4, pinnedBytes(largest, 1)-1); ok {
		t.Error("a budget that cannot hold the largest size at one QP was accepted")
	}
}

func TestLatencyRunsAtTheSweptSize(t *testing.T) {
	p := rdmaPort{Device: "mlx5_0", Port: 1, GIDIndex: -1}
	for _, tc := range []struct{ latBytes, want int }{{0, 2}, {65536, 65536}} {
		args := strings.Join(latArgs(p, plan{latIters: 10, latBytes: tc.latBytes, perftestPort: 18515}, ""), " ")
		if !strings.Contains(args, fmt.Sprintf("-s %d ", tc.want)) {
			t.Errorf("latBytes=%d: %s, want -s %d", tc.latBytes, args, tc.want)
		}
	}
}

func TestSweepPointSeconds(t *testing.T) {
	for _, tc := range []struct{ bw, n, want int }{{40, 4, 10}, {40, 8, 5}, {40, 0, 40}, {10, 8, minSweepPointSeconds}} {
		if got := sweepPointSeconds(tc.bw, tc.n); got != tc.want {
			t.Errorf("sweepPointSeconds(%d, %d) = %d, want %d", tc.bw, tc.n, got, tc.want)
		}
	}
}

// THE SHAPE IS THE FINDING. Two links with the same large-message bandwidth:
// one healthy, one whose small messages are slow. bandwidthGbps (the best
// point) and the plateau cannot tell them apart; the knee can.
func TestTheKneeSeesWhatThePeakCannot(t *testing.T) {
	healthy := []sweepPoint{{4096, 60}, {65536, 85}, {1 << 20, 99.6}, {8 << 20, 99.5}}
	degraded := []sweepPoint{{4096, 8}, {65536, 40}, {1 << 20, 99.6}, {8 << 20, 99.5}}
	hp, hk, ok := sweepShape(healthy)
	if !ok {
		t.Fatal("no shape for a four-point curve")
	}
	dp, dk, ok := sweepShape(degraded)
	if !ok {
		t.Fatal("no shape for a four-point curve")
	}
	if hk != 4096 || dk != 1<<20 {
		t.Errorf("knees = %d (healthy), %d (degraded); want 4096 and 1048576", hk, dk)
	}
	if fmt.Sprintf("%.2f", hp) != fmt.Sprintf("%.2f", dp) {
		t.Errorf("fixture is wrong: the two plateaus must agree (%.2f vs %.2f) for the knee to be the only difference", hp, dp)
	}
	if _, _, ok := sweepShape(healthy[:2]); ok {
		t.Error("two points were given a shape; a knee needs a curve")
	}
	if _, _, ok := sweepShape([]sweepPoint{{4096, 0}, {65536, 0}, {1 << 20, 0}}); ok {
		t.Error("a curve that carried no traffic was given a shape")
	}
}

// What a sweep cell reports, through the REAL parser: every name registered,
// every value where it should be, and a point perftest reported at a size the
// sweep did not ask for dropped rather than mislabelled.
func TestSweepMetricsReachTheOperatorRegistered(t *testing.T) {
	sweep := []int64{4096, 65536, 1 << 20}
	bw := []bwResult{{Bytes: 4096, AverageGbps: 61.2}, {Bytes: 65536, AverageGbps: 99.4}, {Bytes: 1 << 20, AverageGbps: 99.60},
		{Bytes: 2048, AverageGbps: 1}}
	lat := []latResult{{Bytes: 4096, AvgUs: 2.1}, {Bytes: 65536, AvgUs: 7.9}, {Bytes: 1 << 20, AvgUs: 88.4}}
	var b strings.Builder
	for _, kv := range sweepMetrics(sweep, bw, lat) {
		fmt.Fprintf(&b, "%s=%s\n", kv[0], kv[1])
	}
	res := runner.Parse(kind, b.String()+"IB_WRITE_BW_PASS: ok\n", 0)
	if len(res.InvalidNames) != 0 {
		t.Fatalf("invalid names: %v", res.InvalidNames)
	}
	want := map[string]string{
		"bandwidthAt4KiBGbps":  "61.20",
		"bandwidthAt64KiBGbps": "99.40",
		"bandwidthAt1MiBGbps":  "99.60",
		"latencyAt4KiBUs":      "2.10",
		"latencyAt64KiBUs":     "7.90",
		"latencyAt1MiBUs":      "88.40",
		"bandwidthPlateauGbps": "99.50",
		"bandwidthKneeBytes":   "4096",
	}
	if !reflect.DeepEqual(res.Metrics, want) {
		t.Errorf("metrics = %v\nwant %v", res.Metrics, want)
	}
	for name := range res.Metrics {
		m, ok := contract.Lookup(name)
		if !ok {
			t.Errorf("%s is not registered in pkg/contract", name)
			continue
		}
		if !m.SafeToThresholdOn() {
			t.Errorf("%s is not gateable; every point of the curve must be", name)
		}
	}
}

func TestBestBandwidthAndSmallestLatency(t *testing.T) {
	best, ok := bestBandwidth([]bwResult{{Bytes: 4096, AverageGbps: 60}, {Bytes: 1 << 20, AverageGbps: 99}, {Bytes: 8 << 20, AverageGbps: 98}})
	if !ok || best.Bytes != 1<<20 {
		t.Errorf("bestBandwidth = %+v, %v", best, ok)
	}
	if _, ok := bestBandwidth(nil); ok {
		t.Error("bestBandwidth of nothing found something")
	}
	pts := []latResult{{Bytes: 65536, AvgUs: 8}, {Bytes: 4096, AvgUs: 2}}
	if got, ok := smallestLatency(pts, 4096); !ok || got.AvgUs != 2 {
		t.Errorf("smallestLatency = %+v, %v", got, ok)
	}
	// The smallest size's phase was lost: latencyUs must be omitted, not
	// quietly replaced by a larger size's number.
	if _, ok := smallestLatency(pts[:1], 4096); ok {
		t.Error("smallestLatency answered with a different size's point")
	}
}
