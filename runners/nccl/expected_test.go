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
		msg, err := acceleratorShortfall(c.visible, c.expected, c.limitsSet, c.limits, false, "", "nvidia.com/gpu")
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

// A pod whose GPUs came from DRA claims has limits that name no GPU. Read
// alone, those limits capped what the pod should reach at zero, so a node
// that lost three of its four claimed GPUs was not short at all. The claims
// count, as device_fold.h's planIteration counts them.
func TestAShortfallCountsDRAClaims(t *testing.T) {
	cases := []struct {
		name            string
		limits          string
		limitsSet       bool
		claims          string
		visible         int
		names           []string
		wantMsgContains string
		wantErr         string
	}{
		{"four claimed, one visible", "memory=1Gi", true, "gpu.nvidia.com=4,compute-domain-default-channel.nvidia.com=1", 1, nil, "devicesMissing=3", ""},
		{"four claimed, four visible", "memory=1Gi", true, "gpu.nvidia.com=4", 4, nil, "", ""},
		{"claims with no limits", "", false, "gpu.nvidia.com=2", 1, nil, "devicesMissing=1", ""},
		{"limits and claims add", "nvidia.com/gpu=2", true, "mig.nvidia.com=2", 3, nil, "devicesMissing=1", ""},
		{"a channel claim is no GPU", "memory=1Gi", true, "compute-domain-default-channel.nvidia.com=1", 0, nil, "", ""},
		{"an All claim owes the whole node", "memory=1Gi", true, "gpu.nvidia.com=all", 6, nil, "devicesMissing=2", ""},
		{"another vendor's class", "memory=1Gi", true, "gpu.amd.com=8", 0, nil, "", ""},
		{"both vendors' runner counts AMD claims", "memory=1Gi", true, "gpu.amd.com=8", 0, []string{"nvidia.com/gpu", "amd.com/gpu"}, "devicesMissing=8", ""},
		{"unestablished count", "", false, "gpu.nvidia.com=?", 8, nil, "", "BURNIN_RESOURCE_CLAIMS"},
		{"set but empty", "", false, "", 8, nil, "", "set but empty"},
		{"a VFIO class", "", false, "vfio.gpu.nvidia.com=1", 8, nil, "", "vfio.gpu.nvidia.com"},
	}
	for _, c := range cases {
		names := c.names
		if names == nil {
			names = []string{"nvidia.com/gpu"}
		}
		msg, err := acceleratorShortfall(c.visible, "8", c.limitsSet, c.limits, true, c.claims, names...)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: err = %v, want one naming %q", c.name, err, c.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.wantMsgContains == "" && msg != "" {
			t.Errorf("%s: unexpected fail %q", c.name, msg)
		}
		if c.wantMsgContains != "" && !strings.Contains(msg, c.wantMsgContains) {
			t.Errorf("%s: msg = %q, want %s", c.name, msg, c.wantMsgContains)
		}
	}
	// The env wrapper reads the variable.
	setExpected(t, "4", "memory=1Gi")
	t.Setenv("BURNIN_RESOURCE_CLAIMS", "gpu.nvidia.com=4")
	if msg, err := acceleratorShortfallFromEnv(2, "nvidia.com/gpu"); err != nil || !strings.Contains(msg, "devicesMissing=2") {
		t.Errorf("acceleratorShortfallFromEnv: msg=%q err=%v, want devicesMissing=2", msg, err)
	}
}
