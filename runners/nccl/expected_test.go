// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"strings"
	"testing"
)

// setExpected sets BURNIN_EXPECTED_ACCELERATORS and BURNIN_RESOURCE_LIMITS for
// one test; "unset" removes the variable rather than setting it empty, because
// the two mean different things to the helper.
func setExpected(t *testing.T, expected, limits string) {
	t.Helper()
	for k, v := range map[string]string{"BURNIN_EXPECTED_ACCELERATORS": expected, "BURNIN_RESOURCE_LIMITS": limits} {
		t.Setenv(k, v)
		if v == "unset" {
			os.Unsetenv(k)
		}
	}
}

// A node the operator knows carries accelerators is never "not applicable":
// fewer visible than expected is a Fail, where it used to be NCCL_SKIP.
func TestExpectedAcceleratorsTurnTheNoGPUSkipIntoAFail(t *testing.T) {
	setExpected(t, "8", "unset")
	code, done := expectedAcceleratorCheck(0)
	if !done || code != exitFail {
		t.Fatalf("none visible on a node expected to carry 8: code=%d done=%v, want Fail", code, done)
	}
	if code, done := expectedAcceleratorCheck(6); !done || code != exitFail {
		t.Errorf("6 of 8 visible: code=%d done=%v, want Fail", code, done)
	}
	if _, done := expectedAcceleratorCheck(8); done {
		t.Error("8 of 8 visible must carry on to the collective")
	}
}

func TestWithoutAnExpectationNoGPUIsStillASkip(t *testing.T) {
	setExpected(t, "unset", "unset")
	if _, done := expectedAcceleratorCheck(0); done {
		t.Error("with no expectation the check must leave the existing skip alone")
	}
	setExpected(t, "0", "unset")
	if _, done := expectedAcceleratorCheck(0); done {
		t.Error("an expectation of 0 is not an expectation")
	}
}

func TestAMalformedExpectationIsAnError(t *testing.T) {
	setExpected(t, "two", "unset")
	if code, done := expectedAcceleratorCheck(2); !done || code != exitError {
		t.Errorf("code=%d done=%v, want Error", code, done)
	}
}

func TestAShortfallIsCappedByThePodsOwnAllocation(t *testing.T) {
	cases := []struct {
		name            string
		expected        string
		limits          string
		limitsSet       bool
		visible         int
		wantMsgContains string
	}{
		{"one card of eight, one visible", "8", "nvidia.com/gpu=1,memory=2Gi", true, 1, ""},
		{"one card of eight, none visible", "8", "nvidia.com/gpu=1", true, 0, "devicesMissing=1"},
		{"whole node, one short", "8", "nvidia.com/gpu=8", true, 7, "devicesMissing=1"},
		{"no accelerator requested", "8", "memory=2Gi", true, 0, ""},
		{"no limits at all", "8", "", false, 3, "devicesMissing=5"},
		{"unset expectation", "", "nvidia.com/gpu=8", true, 0, ""},
	}
	for _, c := range cases {
		msg, err := acceleratorShortfall(c.visible, c.expected, c.limitsSet, c.limits, "nvidia.com/gpu")
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.wantMsgContains == "" && msg != "" {
			t.Errorf("%s: unexpected fail %q", c.name, msg)
		}
		if c.wantMsgContains != "" && (!strings.HasPrefix(msg, "ExpectedHardwareAbsent") || !strings.Contains(msg, c.wantMsgContains)) {
			t.Errorf("%s: msg = %q, want ExpectedHardwareAbsent ... %s", c.name, msg, c.wantMsgContains)
		}
	}
}
