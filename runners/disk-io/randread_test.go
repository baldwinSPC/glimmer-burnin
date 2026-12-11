// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTheRandomPassReadsTheFileItWasGiven(t *testing.T) {
	buffered(t)
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, make([]byte, 64*randBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := randReadPass(path, 64*randBlock, 4, time.Now().Add(300*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if !r.reached || r.ops == 0 || r.elapsed <= 0 || r.iops() <= 0 {
		t.Errorf("result = ops %d elapsed %s reached %v", r.ops, r.elapsed, r.reached)
	}
	if _, ok := r.p99Us(); !ok {
		t.Error("no p99 from a pass that counted reads")
	}
}

// A file too small to hold one block measured nothing, and says so.
func TestAFileWithNoWholeBlockIsRefused(t *testing.T) {
	buffered(t)
	if _, err := randReadPass(filepath.Join(t.TempDir(), "f"), randBlock-1, 4, time.Now().Add(time.Second)); err == nil {
		t.Error("a sub-block file was read")
	}
}

// An open that fails never reached the device: reached stays false, which is
// what makes the caller report Error rather than Fail.
func TestAnUnopenableFileHasNotReachedTheDevice(t *testing.T) {
	buffered(t)
	r, err := randReadPass(filepath.Join(t.TempDir(), "missing"), 64*randBlock, 2, time.Now().Add(100*time.Millisecond))
	if err == nil || r.reached {
		t.Errorf("err=%v reached=%v", err, r.reached)
	}
}

func TestP99FromTheHistogram(t *testing.T) {
	r := randResult{hist: newLatHist()}
	for i := 0; i < 98; i++ {
		r.hist.record(80)
	}
	r.hist.record(85)
	r.hist.record(900)
	if p, ok := r.p99Us(); !ok || p != 85 {
		t.Errorf("p99 = %v %v, want 85", p, ok)
	}
	if _, ok := (randResult{hist: newLatHist()}).p99Us(); ok {
		t.Error("an empty histogram produced a p99")
	}
}

// The first histogram stopped at 20 ms and left a slower p99 unreported, so a
// ceiling gate on it failed as "not reported" instead of showing the number.
func TestATailPast20msIsReportedNotDropped(t *testing.T) {
	h := newLatHist()
	for i := 0; i < 90; i++ {
		h.record(100)
	}
	for i := 0; i < 10; i++ {
		h.record(30_000) // 30 ms
	}
	p, ok := h.quantile(0.99)
	if !ok {
		t.Fatal("a p99 of 30 ms was reported as unmeasured")
	}
	// Coarse tier: the bucket's upper edge, within 100 us above the truth and
	// never below it.
	if p < 30_000 || p > 30_100 {
		t.Errorf("p99 = %v us, want 30000..30100", p)
	}
}

func TestATailPastTheHistogramIsTheSlowestReadSeenNotAClampedRange(t *testing.T) {
	h := newLatHist()
	for i := 0; i < 50; i++ {
		h.record(100)
	}
	for i := 0; i < 50; i++ {
		h.record(2_500_000 + int64(i))
	}
	p, ok := h.quantile(0.99)
	if !ok || p != 2_500_049 {
		t.Errorf("p99 = %v %v, want the slowest sample, 2500049", p, ok)
	}
}

func TestMergingHistogramsKeepsEverySample(t *testing.T) {
	a, b := newLatHist(), newLatHist()
	a.record(5)
	b.record(25_000)
	b.record(3_000_000)
	a.merge(b)
	if a.total() != 3 || a.maxUs != 3_000_000 {
		t.Errorf("total %d max %d", a.total(), a.maxUs)
	}
}

func TestTheSequentialReadCannotTakeTheRandomPassesShare(t *testing.T) {
	now := time.Now()
	dl := now.Add(40 * time.Second)
	if got := splitReadWindow(now, dl).Sub(now); got != 20*time.Second {
		t.Errorf("sequential read gets %s of 40s, want 20s", got)
	}
	if got := splitReadWindow(now, now.Add(-time.Second)); !got.Equal(now) {
		t.Errorf("a past deadline produced %v", got)
	}
}
