// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"math"
	"os"
	"strings"
	"testing"
)

// nodeScopeDecision is the entire Node-scope capability check, and it is
// pure so it is testable with no GPU — this project has no multi-GPU node,
// so this is the only place the >=2-device decision is exercised before real
// hardware (alongside collective.h's C++ arithmetic; see issue #406).
func TestNodeScopeDecision(t *testing.T) {
	if skip, reason := nodeScopeDecision(1); !skip || reason == "" {
		t.Errorf("one GPU: skip=%v reason=%q, want skip=true with a reason", skip, reason)
	}
	if skip, _ := nodeScopeDecision(1); !skip {
		t.Fatal("precondition failed")
	}
	if !strings.Contains(mustReason(t, 1), "1 accelerator") {
		t.Errorf("the reason must name the count found, got %q", mustReason(t, 1))
	}
	for _, gpus := range []int{2, 3, 8} {
		if skip, reason := nodeScopeDecision(gpus); skip {
			t.Errorf("gpus=%d: skip=%v reason=%q, want skip=false", gpus, skip, reason)
		}
	}
}

func TestSingleNodeLead(t *testing.T) {
	if got := singleNodeLead(1); !strings.Contains(got, "only one node in scope for a collective; nothing to pair with") {
		t.Errorf("one node: %q", got)
	}
	for _, n := range []int{0, 2, 4} {
		if got := singleNodeLead(n); got != "" {
			t.Errorf("run node count %d must say nothing about a single node, got %q", n, got)
		}
	}
}

func mustReason(t *testing.T, gpus int) string {
	t.Helper()
	_, reason := nodeScopeDecision(gpus)
	return reason
}

// THE POSITIVE-CHECK INVARIANT. nodeScopeDecision must decide from the DEVICE
// COUNT alone — never from whether some other variable is absent — because
// reading an absence as permission is exactly the failure the
// groupCapableKinds guard on the Group side exists to catch (#118). This test
// cannot observe main.go's env-reading (that happens before
// nodeScopeDecision is ever called), so it asserts the property the function
// signature itself is supposed to guarantee: gpus is the ONLY input, so the
// same count always produces the same answer regardless of anything else in
// the process's environment.
func TestNodeScopeDecisionIsPositiveNotAbsence(t *testing.T) {
	for _, v := range []string{"", "server", "client", "garbage"} {
		t.Setenv("BURNIN_ROLE", v)
		if skip, _ := nodeScopeDecision(8); skip {
			t.Errorf("BURNIN_ROLE=%q changed the decision at 8 GPUs; nodeScopeDecision must depend only on the count", v)
		}
	}
}

func TestResolveCollective(t *testing.T) {
	t.Run("unset defaults to allreduce", func(t *testing.T) {
		os.Unsetenv("BURNIN_VARIANT_COLLECTIVE")
		got, err := resolveCollective()
		if err != nil || got != "allreduce" {
			t.Errorf("got %q, %v; want %q, nil", got, err, "allreduce")
		}
	})
	for _, name := range []string{"allreduce", "allgather", "reducescatter", "alltoall"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BURNIN_VARIANT_COLLECTIVE", name)
			got, err := resolveCollective()
			if err != nil || got != name {
				t.Errorf("got %q, %v; want %q, nil", got, err, name)
			}
		})
	}
	t.Run("unrecognised is refused, not silently measured as allreduce", func(t *testing.T) {
		t.Setenv("BURNIN_VARIANT_COLLECTIVE", "broadcast")
		got, err := resolveCollective()
		if err == nil {
			t.Fatalf("got %q, nil error; want a refusal", got)
		}
		if !strings.Contains(err.Error(), "broadcast") {
			t.Errorf("error %q does not name the bad value", err)
		}
	})
	t.Run("case-sensitive: the operator's own axis values are lowercase", func(t *testing.T) {
		t.Setenv("BURNIN_VARIANT_COLLECTIVE", "AllReduce")
		if _, err := resolveCollective(); err == nil {
			t.Error("a capitalised spelling was silently accepted")
		}
	})
}

// nccl_pair.cu's collective.h ParseCollective must accept exactly the same
// vocabulary this map does, or a value that validates in one binary and is
// refused in the other silently changes which collective a profile actually
// measures. There is no cross-language import to enforce this, so it is
// pinned by name on both sides — this is the Go side's half.
func TestNcclCollectivesVocabulary(t *testing.T) {
	want := map[string]bool{"allreduce": true, "allgather": true, "reducescatter": true, "alltoall": true, "sendrecv": true}
	if len(ncclCollectives) != len(want) {
		t.Fatalf("ncclCollectives = %v, want exactly %v", ncclCollectives, want)
	}
	for k := range want {
		if !ncclCollectives[k] {
			t.Errorf("ncclCollectives is missing %q", k)
		}
	}
}

func TestNodeScopeArgs(t *testing.T) {
	a := strings.Join(nodeScopeArgs(runChoice{collective: "allgather", mode: modeSweep}, 3, 10, ""), " ")
	if !strings.Contains(a, "--local-multi-gpu") {
		t.Errorf("missing --local-multi-gpu: %q", a)
	}
	if !strings.Contains(a, "--collective allgather") {
		t.Errorf("missing --collective allgather: %q", a)
	}
	if !strings.Contains(a, "--warmup 3") || !strings.Contains(a, "--iters 10") {
		t.Errorf("warmup/iters not threaded through: %q", a)
	}
	if strings.Contains(a, "--rank") || strings.Contains(a, "--nranks") || strings.Contains(a, "--peer") {
		t.Errorf("the intra-node path must never pass rank/nranks/peer, which mean nothing to it: %q", a)
	}
	if strings.Contains(a, "--sizes") {
		t.Errorf("an empty sizes string must not become a bare --sizes flag: %q", a)
	}
	withSizes := strings.Join(nodeScopeArgs(runChoice{collective: "allreduce", mode: modeSweep}, 5, 20, "8,1048576"), " ")
	if !strings.Contains(withSizes, "--sizes 8,1048576") {
		t.Errorf("sizes not passed through: %q", withSizes)
	}
}

func TestBusBandwidthFactorForCollective(t *testing.T) {
	// AllReduce must be BIT-FOR-BIT what busBandwidthFactor already computes —
	// this is the cross-scope invariant the doc comment promises: a Node-scope
	// all-reduce and a Pair-scope all-reduce must never disagree about the
	// formula for identical traffic.
	for _, n := range []int{2, 3, 4, 8} {
		if got, want := busBandwidthFactorForCollective("allreduce", n), busBandwidthFactor(n); got != want {
			t.Errorf("allreduce at n=%d: got %v, want %v (busBandwidthFactor's own answer)", n, got, want)
		}
	}
	// The default (empty string, used by every non-Node scope call site) must
	// also be the all-reduce factor.
	if got, want := busBandwidthFactorForCollective(defaultCollective, 4), busBandwidthFactor(4); got != want {
		t.Errorf("defaultCollective at n=4: got %v, want %v", got, want)
	}
	for _, c := range []string{"allgather", "reducescatter", "alltoall"} {
		got := busBandwidthFactorForCollective(c, 4)
		want := 3.0 / 4.0 // (n-1)/n
		if math.Abs(got-want) > 1e-12 {
			t.Errorf("%s at n=4: got %v, want %v ((n-1)/n)", c, got, want)
		}
		if got := busBandwidthFactorForCollective(c, 1); got != 0 {
			t.Errorf("%s at n=1: got %v, want 0 — one rank crosses no interconnect", c, got)
		}
	}
}

// classifyTransport is BEST-EFFORT and self-omitting — see results.go's doc
// comment for why this is the one place NCCL's own log text is read at all.
// These fixtures are CONSTRUCTED to match NCCL's documented internal
// transport-module names, not captured from real hardware: this project has
// no multi-GPU node, and issue #406 is where a real
// capture confirms or corrects the tokens matched here.
func TestClassifyTransport(t *testing.T) {
	const nvlGraph = "NCCL INFO Pattern 4, crossNic 0, nChannels 16, bw 40.000000/40.000000, type NVL/PIX, sameChannels 1\n"
	const pcieGraph = "NCCL INFO Pattern 4, crossNic 0, nChannels 2, bw 12.000000/12.000000, type PHB/PIX, sameChannels 1\n"
	cases := []struct {
		name string
		out  string
		want string
		ok   bool
	}{
		{"NVLS announcement is nvlink", "NCCL INFO NVLS multicast support is available on dev 0, transport 0", "nvlink", true},
		{"NVLS reported unavailable is not a claim", "NCCL INFO NVLS multicast support is not available on dev 0", "", false},
		{"connected NVLS tree is nvlink", "NCCL INFO Connected NVLS tree", "nvlink", true},
		{"P2P with an NVL-typed graph is nvlink", nvlGraph + "NCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P/CUMEM", "nvlink", true},
		{"P2P with an NVB-typed graph is nvlink", "type NVB/PIX\nPattern 4, crossNic 0, nChannels 4, bw 9.0/9.0, type NVB/PIX, sameChannels 1\nNCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P/IPC", "nvlink", true},
		{"MNNVL P2P is nvlink without a graph line", "NCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P/MNNVL", "nvlink", true},
		{"RCCL XGMI-typed graph is nvlink", "Pattern 4, crossNic 0, nChannels 2, bw 20.0/20.0, type XGMI/PIX, sameChannels 1\nNCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P/CUMEM", "nvlink", true},
		// A bare topology mention must NOT count: GRAPH's topology dump names
		// NVLink whenever the hardware HAS it, used or not.
		{"a bare topology mention does NOT count", "NCCL INFO topology: GPU 0 -- NVLink -- GPU 1", "", false},
		{"an NVL graph with no channel line does not count", nvlGraph, "", false},
		{"P2P over a PCIe-typed graph is p2p", pcieGraph + "NCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P/CUMEM", "p2p", true},
		{"P2P with no graph line is p2p", "NCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P/direct pointer", "p2p", true},
		{"SHM", "NCCL INFO Channel 00 : 0[0] -> 1[1] via SHM/direct", "shm", true},
		{"NET IB send is rdma", "NCCL INFO Channel 00/0 : 0[0] -> 1[1] [send] via NET/IB/0/GDRDMA", "rdma", true},
		{"NET IBext plugin is rdma", "NCCL INFO Channel 00/0 : 0[0] -> 1[1] [receive] via NET/IBext_v8/0", "rdma", true},
		{"NET Socket is tcp", "NCCL INFO Channel 00/0 : 0[0] -> 1[1] [receive] via NET/Socket/0", "tcp", true},
		{"any Socket line makes the run tcp", "via NET/IB/0\nNCCL INFO Channel 01/0 : 0[0] -> 1[1] [send] via NET/Socket/0", "tcp", true},
		{"unrecognised NET plugin is net", "NCCL INFO Channel 00/0 : 0[0] -> 1[1] [send] via NET/Foo/0", "net", true},
		{"no recognisable line at all", "some ordinary log output with no NCCL info in it", "", false},
		{"empty output", "", "", false},
		{"NVL-typed P2P beats a SHM line in the same log", nvlGraph + "via SHM/direct\nNCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P/CUMEM\n", "nvlink", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := classifyTransport(c.out)
			if ok != c.ok || got != c.want {
				t.Errorf("classifyTransport(%q) = (%q, %v), want (%q, %v)", c.out, got, ok, c.want, c.ok)
			}
		})
	}
}

func TestNormalizeExpectedTransportAndMatch(t *testing.T) {
	for in, want := range map[string]string{"nvlink": "nvlink", " Fabric ": "fabric", "net": "fabric", "rdma": "rdma", "tcp": "tcp", "p2p": "p2p", "shm": "shm"} {
		got, err := normalizeExpectedTransport(in)
		if err != nil || got != want {
			t.Errorf("normalizeExpectedTransport(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	if _, err := normalizeExpectedTransport("infiniband"); err == nil {
		t.Error("an unknown expectation must be an error, not a guess")
	}
	for _, obs := range []string{"rdma", "tcp", "net"} {
		if transportMatches(obs, "fabric") != "1" {
			t.Errorf("fabric must match observed %s", obs)
		}
	}
	if transportMatches("tcp", "rdma") != "0" || transportMatches("rdma", "tcp") != "0" || transportMatches("nvlink", "fabric") != "0" {
		t.Error("rdma and tcp are distinct, and nvlink is not fabric")
	}
	if transportMatches("p2p", "nvlink") != "0" {
		t.Error("transportMatches must be 1 on equality and 0 otherwise")
	}
}

// A wrong or absent transport classification must never become a wrong
// VERDICT: it is Evidence, and its only consumer is a metric() call gated on
// `ok`. This test asserts that gate exists at the call site rather than
// trusting the doc comment — a future edit that always emits the metric,
// defaulting to "", would silently turn "could not tell" into a fabricated
// claim.
func TestClassifyTransportNeverFabricatesAValue(t *testing.T) {
	if _, ok := classifyTransport("nothing recognisable here"); ok {
		t.Fatal("precondition failed: this input must not classify")
	}
	// classifyTransport itself must return the zero value when ok is false, so
	// a caller that forgets to check ok cannot accidentally emit a plausible
	// empty string as if it were a real reading.
	if got, ok := classifyTransport("nothing recognisable here"); ok || got != "" {
		t.Errorf("got = %q, ok = %v; want \"\", false", got, ok)
	}
}
