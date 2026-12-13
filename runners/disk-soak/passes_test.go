// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// buffered swaps O_DIRECT for an ordinary open: the pass accounting and the
// verification are what is under test, and a developer's tmpfs has no O_DIRECT.
func buffered(t *testing.T) {
	t.Helper()
	original := openSoakFile
	openSoakFile = func(path string, flags int, perm os.FileMode) (*os.File, error) {
		return os.OpenFile(path, flags, perm)
	}
	t.Cleanup(func() { openSoakFile = original })
}

const block = 64 * 1024

// fakeClock replaces soakNow with a clock that ticks 1ms per read, so every
// pass takes measurable time, and returns its epoch and a function that jumps
// it forward. Pass counts are then fixed by the code, not by the machine.
func fakeClock(t *testing.T) (epoch time.Time, jump func(time.Duration)) {
	t.Helper()
	epoch = time.Unix(1_000_000, 0)
	var elapsed time.Duration
	original := soakNow
	soakNow = func() time.Time { elapsed += time.Millisecond; return epoch.Add(elapsed) }
	t.Cleanup(func() { soakNow = original })
	return epoch, func(d time.Duration) { elapsed += d }
}

func TestSoakRunsCompletePassesUntilTheDeadline(t *testing.T) {
	buffered(t)
	// The clock jumps past the deadline once the third pass has been written.
	epoch, jump := fakeClock(t)
	deadline := epoch.Add(time.Hour)

	path := filepath.Join(t.TempDir(), soakFileName)
	r := soak(path, 4*block, block, deadline, func(pass int) {
		if pass == 3 {
			jump(2 * time.Hour)
		}
	})
	if r.err != nil || !r.created {
		t.Fatalf("err=%v created=%v", r.err, r.created)
	}
	if r.passes != 2 {
		t.Errorf("passes = %d, want 2: pass 3 is cut by the deadline before its read-back completes and is not counted", r.passes)
	}
	if r.verifyErrors != 0 || r.ioErrors != 0 {
		t.Errorf("verifyErrors=%d ioErrors=%d on a healthy file", r.verifyErrors, r.ioErrors)
	}
	if r.writeFloorMBs <= 0 || r.readFloorMBs <= 0 {
		t.Errorf("floors not recorded: write=%v read=%v", r.writeFloorMBs, r.readFloorMBs)
	}
}

// A device that loses one pass's write — returning the previous pass's data —
// and one that flips a bit are both verify errors: the pattern differs per pass
// and per block.
func TestSoakCatchesStaleAndCorruptBlocks(t *testing.T) {
	for name, damage := range map[string]func(path string, pass int){
		"stale block from the previous pass": func(path string, pass int) {
			if pass != 2 {
				return
			}
			f, _ := os.OpenFile(path, os.O_WRONLY, 0)
			defer f.Close()
			buf := make([]byte, block)
			fillPattern(buf, 1, 1)
			_, _ = f.WriteAt(buf, block)
		},
		"one flipped bit": func(path string, pass int) {
			if pass != 1 {
				return
			}
			f, _ := os.OpenFile(path, os.O_RDWR, 0)
			defer f.Close()
			b := make([]byte, 1)
			_, _ = f.ReadAt(b, 3*block+17)
			b[0] ^= 0x10
			_, _ = f.WriteAt(b, 3*block+17)
		},
	} {
		t.Run(name, func(t *testing.T) {
			buffered(t)
			epoch, jump := fakeClock(t)
			path := filepath.Join(t.TempDir(), soakFileName)
			// Pass 3 is cut by the deadline, so exactly passes 1 and 2 are verified.
			r := soak(path, 4*block, block, epoch.Add(time.Hour), func(pass int) {
				damage(path, pass)
				if pass == 3 {
					jump(2 * time.Hour)
				}
			})
			if r.verifyErrors != 1 {
				t.Errorf("verifyErrors = %d, want exactly the one damaged block", r.verifyErrors)
			}
		})
	}
}

func TestSoakRefusesAFileItDidNotCreate(t *testing.T) {
	buffered(t)
	epoch, _ := fakeClock(t)
	path := filepath.Join(t.TempDir(), soakFileName)
	if err := os.WriteFile(path, []byte("someone else's"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := soak(path, 4*block, block, epoch.Add(time.Hour), nil)
	if !r.exists || r.created || r.reached {
		t.Fatalf("exists=%v created=%v reached=%v, want a refusal that touched nothing", r.exists, r.created, r.reached)
	}
	if got, _ := os.ReadFile(path); string(got) != "someone else's" {
		t.Errorf("the pre-existing file was changed to %q", got)
	}
}

// A pass the deadline cuts short is neither counted nor timed, so a window too
// short for one pass yields no floor at all — never a floor of zero.
func TestACutPassIsNotCounted(t *testing.T) {
	buffered(t)
	epoch, _ := fakeClock(t)
	path := filepath.Join(t.TempDir(), soakFileName)
	r := soak(path, 4*block, block, epoch, nil) // the clock has already ticked past it
	if r.passes != 0 || r.writeFloorMBs != 0 || r.readFloorMBs != 0 {
		t.Errorf("passes=%d write=%v read=%v, want nothing counted", r.passes, r.writeFloorMBs, r.readFloorMBs)
	}
}

func TestSafetyRules(t *testing.T) {
	if _, err := soakTarget("relative/dir"); err == nil {
		t.Error("a relative path was accepted")
	}
	if got, err := soakTarget("/mnt/scratch"); err != nil || got != "/mnt/scratch/"+soakFileName {
		t.Errorf("soakTarget = %q, %v", got, err)
	}
	if err := soakSpaceCheck(soakReserveBytes+100, 200); err == nil {
		t.Error("a write that eats into the reserve was allowed")
	}
	if err := soakSpaceCheck(soakReserveBytes+300, 200); err != nil {
		t.Errorf("a write with headroom was refused: %v", err)
	}
}

func TestEmittedMetricNamesObeyTheContract(t *testing.T) {
	emitted := []string{
		"diskIoPath=/mnt/scratch",
		"elapsedS=600.0",
		"diskSoakPasses=40",
		"ioErrors=0",
		"diskSoakVerifyErrors=0",
		"diskSoakWriteFloorMBs=1830.112",
		"diskSoakReadFloorMBs=2950.400",
	}
	res := runner.Parse("disk-soak", strings.Join(emitted, "\n")+"\nDISK_SOAK_PASS", 0)
	if len(res.Metrics) != len(emitted) {
		t.Fatalf("parsed %d metrics from %d lines: %v", len(res.Metrics), len(emitted), res.Metrics)
	}
	for name := range res.Metrics {
		if _, known := contract.Lookup(name); !known {
			t.Errorf("%q is not in the metric registry", name)
		}
	}
	skip := runner.Parse("disk-soak", "DISK_SOAK_SKIP: DISK_SOAK_PATH is not set", 2)
	if skip.Verdict != runner.VerdictSkip {
		t.Errorf("the skip marker parsed as %v", skip.Verdict)
	}
}

// fio, IOR and elbencho are GPL; this runner must stay standard-library-only.
func TestTheRunnerImportsNothingOutsideTheStandardLibrary(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(strings.Split(path, "/")[0], ".") {
				t.Errorf("%s imports %q; this runner must stay standard-library-only", name, path)
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no non-test .go files to check")
	}
}
