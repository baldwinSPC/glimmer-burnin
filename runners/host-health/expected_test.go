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

// This runner never skips, so a node whose GPUs left the bus used to pass on
// whatever counters remained.
func TestAMissingAcceleratorFailsAnOtherwiseCleanNode(t *testing.T) {
	setExpectedEnv(t, "8")
	e := newEmitter()
	e.set("devices_visible", "7")
	code, verdict := applyExpectedAccelerators(e, exitPass, "HOST_HEALTH_OK")
	if code != exitFail || !strings.Contains(verdict, "ExpectedHardwareAbsent") || !strings.Contains(verdict, "devicesMissing=1") {
		t.Errorf("got %d %q, want Fail naming ExpectedHardwareAbsent and devicesMissing=1", code, verdict)
	}
}

func TestNoNVMLOnANodeExpectedToCarryGPUsIsAFailNotAnError(t *testing.T) {
	setExpectedEnv(t, "2")
	e := newEmitter()
	e.set("nvml_status", "absent")
	code, verdict := applyExpectedAccelerators(e, exitError, "HOST_HEALTH_ERROR: no counter")
	if code != exitFail || !strings.HasPrefix(verdict, "HOST_HEALTH_FAULT: ExpectedHardwareAbsent") {
		t.Errorf("got %d %q", code, verdict)
	}
}

func TestAnAMDNodeCountsItsAMDCards(t *testing.T) {
	setExpectedEnv(t, "4")
	e := newEmitter()
	e.set("amd_gpus", "4")
	if code, _ := applyExpectedAccelerators(e, exitPass, "HOST_HEALTH_OK"); code != exitPass {
		t.Errorf("4 of 4 AMD cards must not fail, got %d", code)
	}
}

func TestExistingFaultsAreKeptAlongsideAShortfall(t *testing.T) {
	setExpectedEnv(t, "2")
	e := newEmitter()
	e.set("devices_visible", "1")
	code, verdict := applyExpectedAccelerators(e, exitFail, "HOST_HEALTH_FAULT: xid_count=3")
	if code != exitFail || !strings.Contains(verdict, "xid_count=3") || !strings.Contains(verdict, "ExpectedHardwareAbsent") {
		t.Errorf("got %d %q, want both", code, verdict)
	}
}

func TestWithoutAnExpectationNothingChanges(t *testing.T) {
	setExpectedEnv(t, "unset")
	e := newEmitter()
	if code, verdict := applyExpectedAccelerators(e, exitPass, "HOST_HEALTH_OK"); code != exitPass || verdict != "HOST_HEALTH_OK" {
		t.Errorf("got %d %q", code, verdict)
	}
}

func TestAMalformedExpectationIsAnError(t *testing.T) {
	setExpectedEnv(t, "x")
	if code, _ := applyExpectedAccelerators(newEmitter(), exitPass, "HOST_HEALTH_OK"); code != exitError {
		t.Errorf("got %d, want Error", code)
	}
}
