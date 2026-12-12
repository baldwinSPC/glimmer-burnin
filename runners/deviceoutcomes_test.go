// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// perDeviceSkip is a device's own outcome being set to Skip: the device
// declared that the test does not apply to IT (MIG, an integrated part, an arch
// with no kernel). compute-smoke-rocm records a device's outcome through a
// helper (emitInto) rather than by assignment, so that form is matched too.
var perDeviceSkip = regexp.MustCompile(`exitCode\s*=\s*(kExitSkip|2)\b|emitInto\(\w+,\s*kExitSkip\)`)

// pendingDeviceOutcomes are runners that set a per-device Skip but still fold
// with combineExitCodes, so one such device beside measured ones settles the
// whole test Skip. Empty since #965's follow-up; an entry needs a reason, and
// the test below fails if an entry no longer needs to be here.
var pendingDeviceOutcomes = map[string]string{}

// coveredDeviceOutcomes are the runners known to set a per-device Skip — MIG,
// an integrated part, an arch with no kernel — each of
// which must fold with combineDeviceOutcomes. Listed, not only discovered, so a
// rename that hides one from the scan fails instead of passing vacuously.
// clockprobe-rocm left the list when a missing rated clock became Error
// (#969): it has no per-device Skip left.
var coveredDeviceOutcomes = []string{
	"clockprobe", "compute-smoke", "compute-smoke-rocm", "gemm-sweep", "gemm-sweep-rocm",
	"gpu-burn", "power-swing", "thermal-soak", "vram-pattern", "vram-pattern-rocm",
}

// A device that declares the test inapplicable to ITSELF must not turn a board
// whose other devices were measured into a Skip — the one verdict that
// certifies, discarding the measured devices' verdict with it (#965). A runner
// with a per-device Skip folds with combineDeviceOutcomes and prints
// devices_unjudged.
func TestAPerDeviceSkipDoesNotSkipAMeasuredBoard(t *testing.T) {
	converted := 0
	for _, dir := range runnerDirs(t) {
		code := runnerSource(t, dir)
		if !perDeviceSkip.MatchString(code) {
			if _, pending := pendingDeviceOutcomes[dir]; pending {
				t.Errorf("%s is listed as pending but sets no per-device Skip; remove it from pendingDeviceOutcomes", dir)
			}
			continue
		}
		folds := strings.Contains(code, "combineDeviceOutcomes(")
		prints := strings.Contains(code, `"devices_unjudged=`)
		if _, pending := pendingDeviceOutcomes[dir]; pending {
			if folds {
				t.Errorf("%s now uses combineDeviceOutcomes; remove it from pendingDeviceOutcomes", dir)
			}
			continue
		}
		converted++
		if !folds {
			t.Errorf("%s sets a per-device Skip but does not fold with combineDeviceOutcomes, so one such device "+
				"settles a measured board Skip", dir)
		}
		if !prints {
			t.Errorf("%s does not print devices_unjudged, so a device it set aside is not reported", dir)
		}
	}
	if converted < len(coveredDeviceOutcomes) {
		t.Fatalf("only %d converted runners found, want %d; the scan is not reading the sources it guards",
			converted, len(coveredDeviceOutcomes))
	}
}

// One subtest per covered runner, so each names itself when it regresses.
func TestEachCoveredRunnerFoldsWithCombineDeviceOutcomes(t *testing.T) {
	for _, dir := range coveredDeviceOutcomes {
		t.Run(dir, func(t *testing.T) {
			code := runnerSource(t, dir)
			if !perDeviceSkip.MatchString(code) {
				t.Fatalf("%s no longer sets a per-device Skip; drop it from coveredDeviceOutcomes", dir)
			}
			if strings.Contains(code, "combineExitCodes(codes)") {
				t.Errorf("%s still folds its devices with combineExitCodes", dir)
			}
			if !strings.Contains(code, "combineDeviceOutcomes(codes)") {
				t.Errorf("%s does not fold with combineDeviceOutcomes", dir)
			}
			if !strings.Contains(code, `"devices_unjudged=%d\n"`) {
				t.Errorf("%s does not print devices_unjudged", dir)
			}
		})
	}
}

// runnerSource is a runner directory's non-test C++/CUDA sources, comments
// removed, device_fold.h excluded (it defines both fold functions).
func runnerSource(t *testing.T, dir string) string {
	t.Helper()
	var src strings.Builder
	err := filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		switch filepath.Ext(path) {
		case ".cu", ".cuh", ".cc", ".h":
		default:
			return nil
		}
		if strings.HasSuffix(path, "_test.cc") || filepath.Base(path) == "device_fold.h" {
			return nil
		}
		b, rerr := os.ReadFile(path) //nolint:gosec // a path under runners/, walked by this test
		if rerr != nil {
			return rerr
		}
		src.WriteString(blockComment.ReplaceAllString(lineComment.ReplaceAllString(string(b), ""), ""))
		return nil
	})
	if err != nil {
		t.Fatalf("reading runners/%s: %v", dir, err)
	}
	return src.String()
}

// power-swing's pulse mode set up every device and returned a Skip the moment
// one was in MIG mode, so a single MIG device settled a board whose other
// devices could have been pulsed — while its README said such a device is set
// aside and counted, as the soak modes do. The pulse path holds its devices in
// its own loop (not per-device exit codes), so the scan above cannot see it.
func TestPulseModeSetsAsideAMigDevice(t *testing.T) {
	raw, err := os.ReadFile("power-swing/pulse_train.cuh")
	if err != nil {
		t.Fatal(err)
	}
	code := blockComment.ReplaceAllString(lineComment.ReplaceAllString(string(raw), ""), "")
	if !strings.Contains(code, "setupDevice(") {
		t.Fatal("pulse_train.cuh has no setupDevice call; the scan is not reading the pulse path it guards")
	}
	if regexp.MustCompile(`if \(mig\)\s*return skipped\(`).MatchString(code) {
		t.Error("pulse mode returns a whole-run Skip on one MIG device; set it aside and count it in devices_unjudged")
	}
	if !strings.Contains(code, `"devices_unjudged=%d\n"`) {
		t.Error("pulse mode does not print devices_unjudged, so a MIG device it set aside is not reported")
	}
}
