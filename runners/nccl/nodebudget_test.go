// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// allocationBudget is device_fold.h's parseBudget + planIteration for the
// nvidia.com/ domain (issue #406, item 4): Node scope drives what the pod was
// allocated, and a budget that does not match what is visible is exit 3, never
// a collective over the first N devices.
func TestNodeScopeBudget(t *testing.T) {
	limits := func(v string) budgetEnv { return budgetEnv{limits: v, limitsSet: true} }
	for _, tc := range []struct {
		name    string
		env     budgetEnv
		visible int
		want    string // "" runs; otherwise a fragment of the refusal
	}{
		{"absent: bare metal drives every visible device", budgetEnv{}, 8, ""},
		{"allocated the whole board", limits("nvidia.com/gpu=8"), 8, ""},
		{"other resources beside the board", limits("cpu=4,memory=1Gi,nvidia.com/gpu=8,rdma/hca=1"), 8, ""},
		{"MIG instances are counted", limits("nvidia.com/mig-1g.10gb=2"), 2, ""},
		{"one card of eight visible: the legacy-runtime leak", limits("nvidia.com/gpu=1"), 8,
			"the runtime shows 8 device(s) but this pod was allocated 1; a budget is a count, not an identity"},
		{"four of eight", limits("nvidia.com/gpu=4"), 8, "legacy-runtime host injecting NVIDIA_VISIBLE_DEVICES=all?"},
		{"allocated more than visible", limits("nvidia.com/gpu=4"), 2,
			"this pod was allocated 4 device(s) but the runtime shows 2"},
		{"no NVIDIA resource in the limits", limits("cpu=4,amd.com/gpu=8"), 2, "that is the GPU leak"},
		{"an nvidia.com/ name outside the allow-set", limits("nvidia.com/gpumem=8192"), 8,
			"names nvidia.com/gpumem, a resource under this runner's vendor domain that it does not know how to count"},
		{"a quantity that is not a whole number", limits("nvidia.com/gpu=eight"), 8,
			"the pod's allocation entry nvidia.com/gpu=eight is not name=whole-number"},
		{"set but empty", limits(""), 8, "the pod's allocation entry (set but empty)"},
		{"DRA claims add to the limits", budgetEnv{claims: "gpu.nvidia.com=8", claimsSet: true}, 8, ""},
		{"a DRA claim of fewer than visible", budgetEnv{claims: "gpu.nvidia.com=2,compute-domain-default-channel.nvidia.com=1", claimsSet: true}, 8,
			"the runtime shows 8 device(s) but this pod was allocated 2"},
		{"a DRA claim on every GPU of the node", budgetEnv{limits: "cpu=1", limitsSet: true, claims: "gpu.nvidia.com=all", claimsSet: true}, 8, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := allocationBudget(tc.visible, tc.env)
			switch {
			case tc.want == "" && got != "":
				t.Errorf("refused, want it to run: %s", got)
			case tc.want != "" && !strings.Contains(got, tc.want):
				t.Errorf("got %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// The words are device_fold.h's: the same misconfiguration reads the same from
// this wrapper, from nccl_pair's own check and from nccl-rocm.
func TestNodeScopeBudgetSpeaksTheHeadersWords(t *testing.T) {
	header, err := os.ReadFile(filepath.Join("..", "common", "device_fold.h"))
	if err != nil {
		t.Fatal(err)
	}
	limits := func(v string) budgetEnv { return budgetEnv{limits: v, limitsSet: true} }
	for _, tc := range []struct {
		msg, phrase string
	}{
		{allocationBudget(8, limits("nvidia.com/gpu=1")), "; a budget is a count, not an identity, so which devices are this pod's " +
			"cannot be established (legacy-runtime host injecting NVIDIA_VISIBLE_DEVICES=all?) — no device is measured"},
		{allocationBudget(2, limits("nvidia.com/gpu=4")), "; the allocation is not what the pod asked for, and a fold over a " +
			"partial board would certify devices nobody measured"},
		{allocationBudget(2, limits("cpu=1")), "that is the GPU leak — devices visible that were never allocated — and none of them is measured"},
		{allocationBudget(2, limits("nvidia.com/gpumem=1")), ", a resource under this runner's vendor domain that it does not know " +
			"how to count; the allocation cannot be established, so no device is measured"},
		{allocationBudget(2, limits("nvidia.com/gpu=x")), " is not name=whole-number (or a claim count the operator could not establish"},
	} {
		if !strings.Contains(tc.msg, tc.phrase) {
			t.Errorf("the wrapper says %q, which lacks %q", tc.msg, tc.phrase)
		}
		if !strings.Contains(string(header), tc.phrase) {
			t.Errorf("device_fold.h's planIteration no longer says %q; keep nodebudget.go in step with it", tc.phrase)
		}
	}
}

// run() asks the budget BEFORE the <2-device skip and before the harness: eight
// GPUs under the driver and BURNIN_RESOURCE_LIMITS=nvidia.com/gpu=1 is exit 3,
// and nccl_pair is never started. One GPU with none allocated is the leak, not
// a skip.
func TestNodeScopeRefusesAnAllocationThatIsNotTheBoard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		gpus   int
		limits string
	}{
		{"one allocated, eight visible", 8, "nvidia.com/gpu=1"},
		{"none allocated, one visible", 1, "cpu=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			gpuDir := filepath.Join(dir, "gpus")
			for i := 0; i < tc.gpus; i++ {
				if err := os.MkdirAll(filepath.Join(gpuDir, "0000:"+string(rune('a'+i))+"0:00.0"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			started := filepath.Join(dir, "harness-started")
			harness := filepath.Join(dir, "nccl_pair")
			if err := os.WriteFile(harness, []byte("#!/bin/sh\ntouch '"+started+"'\nexit 3\n"), 0o755); err != nil { //nolint:gosec // a test stub
				t.Fatal(err)
			}
			oldDir, oldPair := nvidiaGPUDir, ncclPair
			nvidiaGPUDir, ncclPair = gpuDir, harness
			t.Cleanup(func() { nvidiaGPUDir, ncclPair = oldDir, oldPair })
			for _, k := range []string{"BURNIN_ROLE", "BURNIN_RANK", "BURNIN_NRANKS", "BURNIN_ROOT_HOST",
				"BURNIN_EXPECTED_ACCELERATORS", "BURNIN_RESOURCE_CLAIMS", "BURNIN_NCCL_EXPECT_TRANSPORT"} {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
			t.Setenv("BURNIN_RESOURCE_LIMITS", tc.limits)
			t.Setenv("BURNIN_DURATION_SECONDS", "10")

			if code := run(); code != exitError {
				t.Errorf("run() = %d, want %d (exit 3: the allocation is not what is visible)", code, exitError)
			}
			if _, err := os.Stat(started); err == nil {
				t.Error("the harness was started: Node scope drove devices this pod was not allocated")
			}
		})
	}
}

// Pair and Group scope drive every visible device as a global rank of its own,
// so the budget is asked there too (#406), before the memlock gate and the
// rendezvous: a rank allocated one card of eight refuses with planIteration's
// words, and never starts nccl_pair or holds a peer. The refusal is checked by
// its words, not only by exit 3, because the memlock gate that follows also
// exits 3 on a host with the container default.
func TestPairAndGroupScopeRefuseAnAllocationThatIsNotTheBoard(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{"Pair server", map[string]string{"BURNIN_ROLE": "server"}},
		{"Pair client", map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "node-b"}},
		{"Group rank 0", map[string]string{"BURNIN_RANK": "0", "BURNIN_NRANKS": "4"}},
		{"Group rank 2", map[string]string{"BURNIN_RANK": "2", "BURNIN_NRANKS": "4", "BURNIN_ROOT_HOST": "node-a"}},
	} {
		for _, lim := range []struct {
			gpus          int
			limits, words string
		}{
			{8, "nvidia.com/gpu=1", "the runtime shows 8 device(s) but this pod was allocated 1"},
			{1, "cpu=1", "that is the GPU leak"},
		} {
			t.Run(tc.name+"/"+lim.limits, func(t *testing.T) {
				dir := t.TempDir()
				gpuDir := filepath.Join(dir, "gpus")
				for i := 0; i < lim.gpus; i++ {
					if err := os.MkdirAll(filepath.Join(gpuDir, "0000:"+string(rune('a'+i))+"0:00.0"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				started := filepath.Join(dir, "harness-started")
				harness := filepath.Join(dir, "nccl_pair")
				if err := os.WriteFile(harness, []byte("#!/bin/sh\ntouch '"+started+"'\nexit 3\n"), 0o755); err != nil { //nolint:gosec // a test stub
					t.Fatal(err)
				}
				oldDir, oldPair := nvidiaGPUDir, ncclPair
				nvidiaGPUDir, ncclPair = gpuDir, harness
				t.Cleanup(func() { nvidiaGPUDir, ncclPair = oldDir, oldPair })
				for _, k := range []string{"BURNIN_ROLE", "BURNIN_PEER_HOST", "BURNIN_RANK", "BURNIN_NRANKS", "BURNIN_ROOT_HOST",
					"BURNIN_EXPECTED_ACCELERATORS", "BURNIN_RESOURCE_CLAIMS", "BURNIN_NCCL_EXPECT_TRANSPORT"} {
					t.Setenv(k, "")
					_ = os.Unsetenv(k)
				}
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				t.Setenv("BURNIN_RESOURCE_LIMITS", lim.limits)
				t.Setenv("BURNIN_DURATION_SECONDS", "10")

				var code int
				out := captureStdout(t, func() { code = run() })
				if code != exitError {
					t.Errorf("run() = %d, want %d (exit 3: the allocation is not what is visible)", code, exitError)
				}
				if !strings.Contains(out, "NCCL_ERROR: ") || !strings.Contains(out, lim.words) {
					t.Errorf("stdout %q lacks the budget refusal %q", out, lim.words)
				}
				if _, err := os.Stat(started); err == nil {
					t.Error("the harness was started: this rank drove devices its pod was not allocated")
				}
			})
		}
	}
}
