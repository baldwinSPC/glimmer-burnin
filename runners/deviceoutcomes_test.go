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
// with no kernel).
var perDeviceSkip = regexp.MustCompile(`exitCode\s*=\s*(kExitSkip|2)\b`)

// pendingDeviceOutcomes are runners that set a per-device Skip but still fold
// with combineExitCodes, so one such device beside measured ones settles the
// whole test Skip. Same shape as #965, outside its list; each entry is removed
// when its runner moves to combineDeviceOutcomes, and the test below fails if
// an entry no longer needs to be here.
var pendingDeviceOutcomes = map[string]string{
	"clockprobe":      "per-device Skip folded by combineExitCodes; follow-up to #965",
	"clockprobe-rocm": "per-device Skip folded by combineExitCodes; follow-up to #965",
	"compute-smoke":   "per-device arch Skip folded by combineExitCodes; follow-up to #965",
	"gemm-sweep":      "per-device Skip folded by combineExitCodes; follow-up to #965",
	"gemm-sweep-rocm": "per-device Skip folded by combineExitCodes; follow-up to #965",
}

// A device that declares the test inapplicable to ITSELF must not turn a board
// whose other devices were measured into a Skip — the one verdict that
// certifies, discarding the measured devices' verdict with it (#965). A runner
// with a per-device Skip folds with combineDeviceOutcomes and prints
// devices_unjudged.
func TestAPerDeviceSkipDoesNotSkipAMeasuredBoard(t *testing.T) {
	converted := 0
	for _, dir := range runnerDirs(t) {
		var src strings.Builder
		_ = filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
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
		code := src.String()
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
	// thermal-soak, gpu-burn, power-swing, vram-pattern, vram-pattern-rocm.
	if converted < 5 {
		t.Fatalf("only %d converted runners found; the scan is not reading the sources it guards", converted)
	}
}
