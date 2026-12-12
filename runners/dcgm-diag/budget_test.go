// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"strings"
	"testing"
)

func setBudgetEnv(t *testing.T, limits string) {
	t.Helper()
	t.Setenv("BURNIN_EXPECTED_ACCELERATORS", "")
	os.Unsetenv("BURNIN_EXPECTED_ACCELERATORS")
	t.Setenv("BURNIN_RESOURCE_LIMITS", limits)
}

// A budget that cannot be read leaves the allocation unknown: the run is an
// Error whatever DCGM sees, never a Skip on "no GPU" or a diagnosis of
// whatever happens to be there.
func TestAnUnreadableBudgetIsAnErrorWhateverTheCount(t *testing.T) {
	for _, limits := range []string{"", "nvidia.com/gpu", "nvidia.com/gpu=two", "nvidia.com/gpu=-1",
		"cpu=4,nvidia.com/gpu.shared=1"} {
		setBudgetEnv(t, limits)
		for _, gpus := range []int{-1, 0, 1, 8} {
			code, marker, msg, done := gpuCountOutcome(gpus)
			if !done || code != exitError || marker != markerError || !strings.Contains(msg, "BURNIN_RESOURCE_LIMITS") {
				t.Errorf("limits %q, %d GPUs: code=%d marker=%q done=%v msg=%q, want an Error naming the budget",
					limits, gpus, code, marker, done, msg)
			}
		}
	}
}

// dcgmi diagnoses the whole node, so seeing more than the pod was allocated is
// the expected shape; seeing fewer means a GPU the pod was given is missing.
func TestABudgetLargerThanWhatDCGMSeesIsAnError(t *testing.T) {
	setBudgetEnv(t, "cpu=4,nvidia.com/gpu=2,memory=1Gi")
	if code, marker, _, done := gpuCountOutcome(1); !done || code != exitError || marker != markerError {
		t.Errorf("2 allocated, 1 seen: code=%d marker=%q done=%v, want Error", code, marker, done)
	}
	if code, _, _, done := gpuCountOutcome(0); !done || code != exitError {
		t.Errorf("2 allocated, 0 seen: code=%d done=%v, want Error, not Skip", code, done)
	}
	if code, _, _, done := gpuCountOutcome(-1); !done || code != exitError {
		t.Errorf("2 allocated, count unreadable: code=%d done=%v, want Error", code, done)
	}
	for _, gpus := range []int{2, 8} {
		if _, _, _, done := gpuCountOutcome(gpus); done {
			t.Errorf("2 allocated, %d seen must go on to the diagnostic", gpus)
		}
	}
	setBudgetEnv(t, "nvidia.com/mig-1g.10gb=3")
	if code, _, _, done := gpuCountOutcome(2); !done || code != exitError {
		t.Errorf("3 MIG instances allocated, 2 seen: code=%d done=%v, want Error", code, done)
	}
}

// With the node known to carry the hardware, a shortfall is still the Fail
// it always was; the budget only lowers what this pod should reach.
func TestAnExpectationShortfallStaysAFail(t *testing.T) {
	setBudgetEnv(t, "nvidia.com/gpu=4")
	t.Setenv("BURNIN_EXPECTED_ACCELERATORS", "4")
	if code, marker, _, done := gpuCountOutcome(3); !done || code != exitFail || marker != markerFail {
		t.Errorf("code=%d marker=%q done=%v, want Fail", code, marker, done)
	}
}

// Limits that name no NVIDIA resource are an established budget of zero, and
// with nothing seen that is still the honest Skip.
func TestLimitsWithoutAnNvidiaResourceSkipAnEmptyNode(t *testing.T) {
	setBudgetEnv(t, "cpu=4,memory=1Gi")
	if code, marker, _, done := gpuCountOutcome(0); !done || code != exitSkip || marker != markerSkip {
		t.Errorf("code=%d marker=%q done=%v, want Skip", code, marker, done)
	}
}

// With no GPU allocated, or no budget at all, an unreadable count still
// settles nothing and the diagnostic runs.
func TestAnUnreadableCountWithNothingAllocatedSettlesNothing(t *testing.T) {
	for _, limits := range []string{"cpu=4", "nvidia.com/gpu=0"} {
		setBudgetEnv(t, limits)
		if _, _, _, done := gpuCountOutcome(-1); done {
			t.Errorf("limits %q: an unreadable count with nothing allocated must go on", limits)
		}
	}
}
