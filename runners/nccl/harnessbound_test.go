// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// nccl_pair that never returns is ended by the runner's own bound, and what it left
// behind is no result: the caller then reports an Error with nothing measured
// (runners/conformance_devicesim_test.go executes that path for a tool that
// faults or is absent). The bound in a real run is the phase's length plus a
// grace of minutes, which no black-box case can wait out.
func TestAToolThatNeverReturnsIsEndedByTheBound(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "nccl_pair")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0o755); err != nil { //nolint:gosec // an executable fake
		t.Fatal(err)
	}
	start := time.Now()
	out, err := runHarness([]string{bin, "--local-multi-gpu"}, nil, 300*time.Millisecond, nil)
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the bound did not end the tool: it ran %s", took)
	}
	if err == nil || !strings.Contains(err.Error(), "did not finish within") {
		t.Fatalf("err = %v, want the bound named", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("a tool that printed nothing left output %q", out)
	}
}
