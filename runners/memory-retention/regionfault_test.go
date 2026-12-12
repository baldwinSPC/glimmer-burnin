// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// faultingRegion maps a file of size bytes and then truncates it to keep
// bytes, so every page past keep raises SIGBUS when touched: the same signal a
// poisoned page raises, from a fault this test can cause on any host.
func faultingRegion(t *testing.T, size, keep int) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "region")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(int64(size)); err != nil {
		t.Fatal(err)
	}
	buf, err := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Munmap(buf) })
	if err := f.Truncate(int64(keep)); err != nil {
		t.Fatal(err)
	}
	return buf
}

// A fault on the region is reported with its offset instead of killing the
// runner, on the single-worker and the parallel paths alike.
func TestAFaultOnTheRegionIsRecoveredAndLocated(t *testing.T) {
	page := os.Getpagesize()
	for _, tc := range []struct {
		name    string
		size    int
		workers int
	}{
		{"one worker", 4 * page, 1},
		{"parallel", 2 << 20, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keep := tc.size / 2
			buf := faultingRegion(t, tc.size, keep)
			addr, faulted := fillPatternParallel(buf, 0x55, tc.workers)
			if !faulted {
				t.Fatal("fill past the truncated end did not report a fault")
			}
			if f := newRegionFault("filling", buf, addr, 0x55); f.offset < int64(keep) || f.offset >= int64(tc.size) {
				t.Errorf("fault offset %d, want inside the truncated half [%d, %d)", f.offset, keep, tc.size)
			}
			vr := verifyPatternParallel(buf, 0x55, tc.workers)
			if !vr.faulted {
				t.Fatal("verify past the truncated end did not report a fault")
			}
			if f := newRegionFault("verifying", buf, vr.faultAddr, 0x55); f.offset < int64(keep) || !strings.Contains(f.Error(), "verifying its own region at offset") {
				t.Errorf("fault %q, want an offset at or past %d", f.Error(), keep)
			}
		})
	}
}

// A clean region reports no fault, and a panic that is not a memory fault is
// not swallowed.
func TestGuardFaultOnlyRecoversMemoryFaults(t *testing.T) {
	if _, faulted := fillPatternParallel(make([]byte, 4096), 1, 1); faulted {
		t.Error("a clean fill reported a fault")
	}
	defer func() {
		if r := recover(); r != "not a fault" {
			t.Errorf("recovered %v, want the original panic re-raised", r)
		}
	}()
	guardFault(func() { panic("not a fault") })
}

// A region fault is a Fail only with a machine check behind it, and the
// verdict names the part; without one it is an Error that says so.
func TestDecideRegionFault(t *testing.T) {
	fault := &regionFault{op: "verifying", offset: 4096, addr: 0x7f0000001000, pattern: 0xAA}
	var logged kmwMemoryErrors
	logged.add("{1}[Hardware Error]: event severity: recoverable")
	logged.add("{1}[Hardware Error]:   DIMM location: P0_Node0_Channel1_Dimm0 DIMM_B1 ")
	res := execResult{patternsCompleted: 2}

	code, reason := decide(res, fault, edacReport{measured: true}, logged, "")
	if code != exitFail || !strings.Contains(reason, "attributed to ghes_dimm=P0_Node0_Channel1_Dimm0 DIMM_B1") ||
		!strings.Contains(reason, "at offset 4096") {
		t.Errorf("with a machine check: %d (%s), want a Fail naming the DIMM and the offset", code, reason)
	}
	code, reason = decide(res, fault, edacReport{measured: true, ue: 1, ueSlots: []string{"mc0/dimm3 (DIMM_D1) +1"}}, kmwMemoryErrors{}, "")
	if code != exitFail || !strings.Contains(reason, "mc0/dimm3 (DIMM_D1) +1") {
		t.Errorf("with an EDAC count: %d (%s), want a Fail naming the slot", code, reason)
	}
	code, reason = decide(res, fault, edacReport{measured: true}, kmwMemoryErrors{}, "")
	if code != exitError || !strings.Contains(reason, "no uncorrected machine-check line was logged") {
		t.Errorf("without one: %d (%s), want an Error saying no machine check was logged", code, reason)
	}
	// A flip found before the fault is corruption whatever the fault was.
	if code, _ := decide(execResult{bitFlips: 1, bytesFlipped: 1}, fault, edacReport{}, kmwMemoryErrors{}, ""); code != exitFail {
		t.Errorf("bit flip with a fault = %d, want exitFail", code)
	}
}
