// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

// Four streams at 100G, one of them starved: the sum is healthy, the spread is
// not, and the retransmits are a rate worth reading rather than a bare count.
const fourStreams = `{
  "end": {
    "streams": [
      {"sender": {"bits_per_second": 30000000000, "bytes": 90000000000, "retransmits": 10, "mean_rtt": 100}},
      {"sender": {"bits_per_second": 30000000000, "bytes": 90000000000, "retransmits": 10, "mean_rtt": 120}},
      {"sender": {"bits_per_second": 30000000000, "bytes": 90000000000, "retransmits": 10, "mean_rtt": 110}},
      {"sender": {"bits_per_second": 10000000000, "bytes": 30000000000, "retransmits": 10, "mean_rtt": 130}}
    ],
    "sum_sent": {"seconds": 24, "bytes": 300000000000, "bits_per_second": 100000000000, "retransmits": 40}
  }
}`

func TestParallelStreamsGiveARateAndASpread(t *testing.T) {
	res, err := parseIperf(fourStreams)
	if err != nil {
		t.Fatal(err)
	}
	rate, ok := res.retransmitRate()
	if !ok || math.Abs(rate-40.0/300.0) > 1e-9 {
		t.Errorf("retransmit rate = %v (ok=%v), want 40 per 300 GB", rate, ok)
	}
	pct, ok := res.streamImbalancePct()
	if !ok || math.Abs(pct-(30-10)/30.0*100) > 1e-9 {
		t.Errorf("imbalance = %v (ok=%v), want 66.67", pct, ok)
	}
	if len(res.StreamGbps) != 4 {
		t.Errorf("read %d streams, want 4", len(res.StreamGbps))
	}
	if math.Abs(res.MeanRttUs-115) > 1e-9 {
		t.Errorf("rtt = %v, want the mean across streams, 115", res.MeanRttUs)
	}
}

func TestOneStreamHasNoSpreadAndNoByteCountHasNoRate(t *testing.T) {
	// Neither is a zero: a spread of 0 would read as a perfectly even path and
	// a rate of 0 as a path that never retransmitted.
	res, err := parseIperf(`{"end": {
		"streams": [{"sender": {"bits_per_second": 1000000000}}],
		"sum_sent": {"seconds": 10, "bits_per_second": 1000000000, "retransmits": 5}
	}}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.streamImbalancePct(); ok {
		t.Error("a single stream reported a spread")
	}
	if _, ok := res.retransmitRate(); ok {
		t.Error("a missing byte count produced a retransmit rate")
	}
}

func TestAHealthyHighSpeedPathIsNotFailedByItsRetransmitCount(t *testing.T) {
	// The false-fail this exists to remove: 40 retransmits over 300 GB is a
	// rate a threshold can accept, where tcpRetransmits Equal 0 could not.
	res, _ := parseIperf(fourStreams)
	rate, _ := res.retransmitRate()
	if res.Retransmits == 0 || rate > 0.5 {
		t.Fatalf("fixture drifted: %d retransmits, rate %v", res.Retransmits, rate)
	}
}

func TestStreamsAreSizedToTheLink(t *testing.T) {
	for speed, want := range map[int]int{
		0: unknownSpeedStreams, -1: unknownSpeedStreams,
		1000: 1, 10000: 1, 25000: 1, 40000: 2, 100000: 4, 200000: 8, 400000: 16, 800000: 16,
	} {
		if got := streamsForLink(speed); got != want {
			t.Errorf("streamsForLink(%d) = %d, want %d", speed, got, want)
		}
	}
}

func TestLinkSpeedIsReadFromSysfsAndUnreadableIsZero(t *testing.T) {
	root := t.TempDir()
	write := func(iface, content string) {
		dir := filepath.Join(root, "sys", "class", "net", iface)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "speed"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("eth100", "100000\n")
	write("down0", "-1\n")
	write("junk0", "fast\n")

	if got := linkSpeedMbps(root, "eth100"); got != 100000 {
		t.Errorf("eth100 = %d", got)
	}
	for _, iface := range []string{"down0", "junk0", "absent0", ""} {
		if got := linkSpeedMbps(root, iface); got != 0 {
			t.Errorf("%q = %d, want 0 (unreadable)", iface, got)
		}
	}
}

func TestStreamsOverrideWinsAndIsCapped(t *testing.T) {
	t.Setenv("TCP_BASELINE_STREAMS", "6")
	if n, _ := chooseStreams(mustPeers(t, "127.0.0.1"), "127.0.0.1"); n != 6 {
		t.Errorf("override gave %d", n)
	}
	t.Setenv("TCP_BASELINE_STREAMS", "5000")
	if n, _ := chooseStreams(mustPeers(t, "127.0.0.1"), "127.0.0.1"); n != maxStreams {
		t.Errorf("uncapped override gave %d", n)
	}
}
