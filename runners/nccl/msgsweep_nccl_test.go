// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The message-size curve (#352): every swept size under its own registered
// name, plus the curve's shape. See results.go for why these names do not
// repeat the mistake option (a) there describes.

func TestNcclSweepSpellingMatchesTheContract(t *testing.T) {
	for b := contract.MinSweepMessageBytes; b <= contract.MaxSweepMessageBytes; b *= 2 {
		got, _ := sizeToken(b)
		want, _ := contract.MessageSizeToken(b)
		if got != want {
			t.Fatalf("sizeToken(%d) = %q, pkg/contract says %q", b, got, want)
		}
	}
}

// The harness's own default sweep, as nccl_pair prints it, through the real
// parser: every size has a registered name, the summary names are unchanged,
// and the shape is reported.
func TestDefaultSweepEmitsTheCurve(t *testing.T) {
	const harness = `RESULT size_bytes=8 time_us=41.180 algbw_gbs=0.0002 busbw_gbs=0.0002
RESULT size_bytes=1048576 time_us=120.000 algbw_gbs=8.7381 busbw_gbs=8.7381
RESULT size_bytes=8388608 time_us=720.000 algbw_gbs=11.6508 busbw_gbs=11.6508
RESULT size_bytes=67108864 time_us=5620.000 algbw_gbs=11.9410 busbw_gbs=11.9410
RESULT size_bytes=268435456 time_us=22400.000 algbw_gbs=11.9838 busbw_gbs=11.9838
RESULT_WRONG 0
`
	s, err := parseSweep(harness)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, kv := range sweepMetrics(s) {
		fmt.Fprintf(&b, "%s=%s\n", kv[0], kv[1])
	}
	res := runner.Parse(kind, b.String(), 0)
	if len(res.InvalidNames) != 0 {
		t.Fatalf("invalid names: %v", res.InvalidNames)
	}
	for name, want := range map[string]string{
		"busBandwidthAt8BGBs":     "0.00",
		"busBandwidthAt1MiBGBs":   "8.74",
		"busBandwidthAt256MiBGBs": "11.98",
		"latencyAt8BUs":           "41.18",
		"latencyAt256MiBUs":       "22400.00",
		"busBandwidthPlateauGBs":  "11.86",
		"busBandwidthKneeBytes":   "1048576",
	} {
		if got := res.Metrics[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if len(res.Metrics) != 12 {
		t.Errorf("want 5 sizes x 2 + 2 shape metrics = 12, got %d: %v", len(res.Metrics), res.Metrics)
	}
	for name := range res.Metrics {
		if m, ok := contract.Lookup(name); !ok || !m.SafeToThresholdOn() {
			t.Errorf("%s is not a registered, gateable name", name)
		}
	}
}

// BURNIN_NCCL_SIZES accepts any byte count. A size with no family name stays
// in the log and in the shape, and gets no per-size metric rather than an
// unregistered one.
func TestASizeWithNoFamilyNameIsNotEmitted(t *testing.T) {
	s := sweep{Samples: []sample{{Bytes: 1000, TimeUs: 30, BusGBs: 0.03}, {Bytes: 1 << 20, TimeUs: 100, BusGBs: 10},
		{Bytes: 1 << 26, TimeUs: 6000, BusGBs: 11}}}
	got := map[string]string{}
	for _, kv := range sweepMetrics(s) {
		got[kv[0]] = kv[1]
	}
	for name := range got {
		if strings.Contains(name, "1000") {
			t.Errorf("%s was emitted for a size no family can name", name)
		}
	}
	if got["busBandwidthKneeBytes"] != "1048576" {
		t.Errorf("knee = %q; the unnamed point still belongs to the curve's shape", got["busBandwidthKneeBytes"])
	}
}

func TestHarnessSizes(t *testing.T) {
	for _, tc := range []struct {
		axis, legacy, want string
		ok                 bool
	}{
		{"", "", "", true},
		{"", " 8,1048576 ", "8,1048576", true},
		{"1048576,8,65536", "", "8,65536,1048576", true},
		{"65536", "1048576", "", false}, // two sources for one cell's sizes
		{"2,65536", "", "", false},      // below one float32 element
		{"1000", "", "", false},         // no family name
	} {
		got, err := harnessSizes(tc.axis, tc.legacy)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("harnessSizes(%q, %q) = %q, %v; want %q ok=%v", tc.axis, tc.legacy, got, err, tc.want, tc.ok)
		}
	}
}
