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

// #1233: a pod that requested no GPU on a node whose default runtime is runc
// is shown none. The GPUs are on the bus; they were never given to the pod.
// That is a refusal to judge (Error) that says how to fix it, not
// ExpectedHardwareAbsent — and never a pass.
func TestGPUsOnTheBusButNotAllocatedAreRefusedNotAbsent(t *testing.T) {
	setExpectedEnv(t, "4")
	os.Unsetenv("BURNIN_RESOURCE_CLAIMS")
	e := newEmitter()
	e.set("nvml_status", "absent")
	e.set("nvidia_pci_gpus", "4")
	code, verdict := applyExpectedAccelerators(e, exitError,
		"HOST_HEALTH_ERROR: 4 NVIDIA GPU(s) are present on the PCI bus but NVML could not read them (nvml_status=absent)")
	if code != exitError || strings.Contains(verdict, "ExpectedHardwareAbsent") ||
		!strings.Contains(verdict, "NotAllocated") || !strings.Contains(verdict, "resources.limits") {
		t.Errorf("got %d %q, want an Error explaining the pod was allocated no GPUs", code, verdict)
	}
	// A measured fault still wins over the refusal.
	if code, _ := applyExpectedAccelerators(e, exitFail, "HOST_HEALTH_FAULT: xid_count=1"); code != exitFail {
		t.Errorf("a measured fault became %d", code)
	}
	// And the refusal can never be a pass.
	if code, _ := applyExpectedAccelerators(e, exitPass, "HOST_HEALTH_OK"); code != exitError {
		t.Errorf("an unallocated node passed: %d", code)
	}
}

// Fewer GPUs on the bus than the node carries is still missing hardware,
// whatever the pod asked for.
func TestUnallocatedButFewerOnTheBusIsStillAbsent(t *testing.T) {
	setExpectedEnv(t, "4")
	os.Unsetenv("BURNIN_RESOURCE_CLAIMS")
	e := newEmitter()
	e.set("nvml_status", "absent")
	e.set("nvidia_pci_gpus", "3")
	code, verdict := applyExpectedAccelerators(e, exitError, "HOST_HEALTH_ERROR: unread")
	if code != exitFail || !strings.Contains(verdict, "ExpectedHardwareAbsent") || !strings.Contains(verdict, "devicesMissing=1") {
		t.Errorf("got %d %q, want Fail with devicesMissing=1", code, verdict)
	}
}

// A pod that WAS allocated GPUs and sees none is short, as before: the refusal
// applies only to a pod that asked for nothing.
func TestAllocatedButInvisibleIsStillAbsent(t *testing.T) {
	setExpectedEnv(t, "4")
	t.Setenv("BURNIN_RESOURCE_LIMITS", "nvidia.com/gpu=4")
	e := newEmitter()
	e.set("nvml_status", "absent")
	e.set("nvidia_pci_gpus", "4")
	code, verdict := applyExpectedAccelerators(e, exitError, "HOST_HEALTH_ERROR: unread")
	if code != exitFail || !strings.Contains(verdict, "ExpectedHardwareAbsent") {
		t.Errorf("got %d %q, want Fail", code, verdict)
	}
}
