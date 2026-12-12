// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"strings"
	"testing"
)

func setExpectedEnv(t *testing.T, expected string) {
	t.Helper()
	t.Setenv("BURNIN_EXPECTED_ACCELERATORS", expected)
	t.Setenv("BURNIN_RESOURCE_LIMITS", "")
	os.Unsetenv("BURNIN_RESOURCE_LIMITS")
	if expected == "unset" {
		os.Unsetenv("BURNIN_EXPECTED_ACCELERATORS")
	}
}

func TestNoGPUIsAFailWhenTheNodeIsKnownToCarryOne(t *testing.T) {
	setExpectedEnv(t, "4")
	code, marker, msg, done := gpuCountOutcome(0)
	if !done || code != exitFail || marker != markerFail || !strings.HasPrefix(msg, "ExpectedHardwareAbsent") {
		t.Errorf("0 of 4: got code=%d marker=%q msg=%q done=%v, want a DCGM_DIAG_FAIL ExpectedHardwareAbsent", code, marker, msg, done)
	}
	if code, _, _, done := gpuCountOutcome(3); !done || code != exitFail {
		t.Errorf("3 of 4: code=%d done=%v, want Fail", code, done)
	}
	if _, _, _, done := gpuCountOutcome(4); done {
		t.Error("4 of 4 must go on to the diagnostic")
	}
}

func TestNoGPUIsStillASkipWithoutAnExpectation(t *testing.T) {
	setExpectedEnv(t, "unset")
	code, marker, _, done := gpuCountOutcome(0)
	if !done || code != exitSkip || marker != markerSkip {
		t.Errorf("got code=%d marker=%q done=%v, want the existing Skip", code, marker, done)
	}
	if _, _, _, done := gpuCountOutcome(-1); done {
		t.Error("an unreadable count settles nothing")
	}
}

func TestAMalformedExpectationIsAnErrorNotASkip(t *testing.T) {
	setExpectedEnv(t, "many")
	if code, marker, _, done := gpuCountOutcome(0); !done || code != exitError || marker != markerError {
		t.Errorf("code=%d marker=%q done=%v, want Error", code, marker, done)
	}
}
