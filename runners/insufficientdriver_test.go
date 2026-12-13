// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cudaGetDeviceCount answers cudaErrorInsufficientDriver when the driver the
// container was given is older than the runtime the image was built with. On a
// pod that was handed GPUs that is a broken node, not one without devices, and
// reading it as "zero visible" makes the run a Skip — the verdict that certifies
// the test as not applying. p2p-link-soak and hpl-mxp's probe once did, while
// every other CUDA runner reports it as an Error. Only cudaErrorNoDevice may
// mean "no device".
func TestInsufficientDriverIsNeverNoDevice(t *testing.T) {
	readers := 0
	for _, dir := range runnerDirs(t) {
		err := filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			switch filepath.Ext(path) {
			case ".cu", ".cuh", ".cc", ".h":
			default:
				return nil
			}
			if strings.HasSuffix(path, "_test.cc") {
				return nil
			}
			raw, rerr := os.ReadFile(path) //nolint:gosec // a path under runners/, walked by this test
			if rerr != nil {
				return rerr
			}
			code := blockComment.ReplaceAllString(lineComment.ReplaceAllString(string(raw), ""), "")
			if strings.Contains(code, "cudaErrorNoDevice") {
				readers++
			}
			if strings.Contains(code, "cudaErrorInsufficientDriver") {
				t.Errorf("%s names cudaErrorInsufficientDriver; an old driver is an Error, never \"no device\"", path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("reading runners/%s: %v", dir, err)
		}
	}
	// Asserted, so a rename that hides every CUDA source fails instead of passing.
	if readers < 10 {
		t.Fatalf("only %d sources read cudaErrorNoDevice; the scan is not reading the CUDA runners", readers)
	}
}
