// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The seam between this runner and the operator; see the same file in
// runners/ib-write-bw for the full rationale. These imports are test-only and
// the image build strips *_test.go, which is what lets the runner's own sources
// stay standard-library-only.

const kind = "gpudirect-rdma"

func osWriteFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }

const clientStdout = `[burnin-gpudirect-rdma] applicability: /sys/kernel/mm/memory_peers: nv_mem
| bw |  1048576    71244            0.00               88.10  		   0.010500
bw_average=88.10
t_avg_usec=2.41
device_count=2
devices_visible=2
devices_unjudged=0
gpudirect_path=dmabuf
gpu_nic_bandwidths=0000:18:00.0@mlx5_0/1=88.10,0000:2a:00.0@mlx5_1/1=91.02
[burnin-gpudirect-rdma] 1048576 bytes x 71244 iterations device-to-device over roceP2p1s0f1 to 10.252.26.239
GPUDIRECT_RDMA_PASS: measured 88.10 Gb/s average into device memory over roceP2p1s0f1 to 10.252.26.239 with 4 QPs at 1048576-byte messages; acceptance is the profile's thresholds to decide
`

func TestEmittedKeysReachTheirCanonicalNames(t *testing.T) {
	res := runner.Parse(kind, clientStdout, 0)
	if res.Verdict != runner.VerdictPass {
		t.Fatalf("verdict = %v, want Pass", res.Verdict)
	}
	for name, want := range map[string]string{
		"bandwidthGbps":    "88.10",
		"latencyUs":        "2.41",
		"deviceCount":      "2",
		"devicesVisible":   "2",
		"devicesUnjudged":  "0",
		"gpudirectPath":    "dmabuf",
		"gpuNicBandwidths": "0000:18:00.0@mlx5_0/1=88.10,0000:2a:00.0@mlx5_1/1=91.02",
	} {
		got, ok := res.Metrics[name]
		if !ok {
			t.Errorf("metric %q missing; the operator got %v", name, res.Metrics)
			continue
		}
		if got != want {
			t.Errorf("metric %q = %q, want %q", name, got, want)
		}
	}
	if len(res.InvalidNames) != 0 {
		t.Errorf("invalid metric names: %v", res.InvalidNames)
	}
	if err := contract.ValidateMetrics(res.Metrics); err != nil {
		t.Errorf("ValidateMetrics: %v", err)
	}
	// The two labels this runner introduced (#656) are registered evidence,
	// not gates.
	for _, name := range []string{"gpudirectPath", "gpuNicBandwidths"} {
		m, ok := contract.Lookup(name)
		if !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		if m.ThresholdUse != contract.ThresholdUseEvidence {
			t.Errorf("%s ThresholdUse = %v, want evidence", name, m.ThresholdUse)
		}
	}
}

// bandwidthGbps is deliberately shared with the ib-write-bw runner: same
// measurand, same link. If this ever needs a name of its own, the reason must be
// that it stopped being the same quantity — not that sharing felt ambiguous.
func TestBandwidthSharesTheCanonicalNameWithIbWriteBw(t *testing.T) {
	m, ok := contract.Lookup("bandwidthGbps")
	if !ok {
		t.Fatal("bandwidthGbps is not registered")
	}
	if !m.SafeToThresholdOn() {
		t.Error("bandwidthGbps must be safe to threshold on: it is this runner's acceptance number")
	}
}

// The whole point of this runner on GB10. Exit 2 must arrive as Skip, because a
// node whose driver says it cannot do GPUDirect RDMA has not failed anything.
func TestSkipOnGB10IsSkipNotFail(t *testing.T) {
	d := decide(applicability{GPUPresent: true},
		probeResult{Devices: []probeDevice{{Bus: "000f:01:00.0", DMABuf: 0, GDR: 0}}}, "")
	if d.Exit != exitSkip {
		t.Fatalf("exit = %d, want %d", d.Exit, exitSkip)
	}
	stdout := "GPUDIRECT_RDMA_SKIP: " + d.Reason + "\n"
	res := runner.Parse(kind, stdout, exitSkip)
	if res.Verdict != runner.VerdictSkip {
		t.Fatalf("verdict = %v, want Skip — a Fail here would permanently indict a healthy link", res.Verdict)
	}
	if len(res.Metrics) != 0 {
		t.Errorf("a skipped run must report no measurements, got %v", res.Metrics)
	}
	// And it must not be laundered into an "unmeasurable" declaration either:
	// the n/a sentinel says "this hardware cannot produce THIS METRIC", whereas
	// this runner is saying "this hardware cannot run this TEST".
	if len(res.Unmeasurable) != 0 {
		t.Errorf("a skipped run must declare nothing unmeasurable, got %v", res.Unmeasurable)
	}
	if !strings.Contains(res.Message, "GPUDIRECT_RDMA_SKIP") {
		t.Errorf("Message = %q, want the skip marker", res.Message)
	}
}

// A GPU and an RDMA device with no working path is an Error (#656): the
// operator must read it as unjudged, never as Skip.
func TestNoWorkingPathIsAnError(t *testing.T) {
	d := decide(applicability{GPUPresent: true},
		probeResult{Devices: []probeDevice{{Bus: "0000:18:00.0", DMABuf: 0, GDR: 1}}}, "")
	if d.Exit != exitError {
		t.Fatalf("exit = %d, want %d", d.Exit, exitError)
	}
	res := runner.Parse(kind, "GPUDIRECT_RDMA_ERROR: "+d.Reason+"\n", d.Exit)
	if res.Verdict != runner.VerdictError {
		t.Fatalf("verdict = %v, want Error", res.Verdict)
	}
}

// The GPU is named by PCI address, never by CUDA ordinal: perftest's
// --use_cuda=<n> is CUDA's 0-based ordinal (cuDeviceGet(n)) in CUDA's own
// order. This runner used to pass ordinal+1, which named the wrong GPU on a
// multi-GPU node and a missing one on a single-GPU node.
func TestCudaArgsNameTheGPUByBusAndThePath(t *testing.T) {
	dm := gpuTarget{Dev: probeDevice{Bus: "0000:18:00.0"}, Path: pathDMABuf}
	if got := strings.Join(cudaArgs(dm), " "); got != "--use_cuda_bus_id=0000:18:00.0 --use_cuda_dmabuf" {
		t.Errorf("dma-buf args = %q", got)
	}
	pm := gpuTarget{Dev: probeDevice{Bus: "0000:2a:00.0"}, Path: pathPeermem}
	if got := strings.Join(cudaArgs(pm), " "); got != "--use_cuda_bus_id=0000:2a:00.0" {
		t.Errorf("peermem args = %q", got)
	}
}

// The CUDA flag is what distinguishes this runner from ib-write-bw. Losing it
// would turn this into a duplicate host-memory test reporting under a name that
// claims device memory.
func TestPerftestArgsAlwaysUseCuda(t *testing.T) {
	p := gpuPair{
		GPU:  gpuTarget{Dev: probeDevice{Bus: "0000:18:00.0"}, Path: pathDMABuf},
		Port: rdmaPort{Device: "roceP2p1s0f1", Port: 1, LinkLayer: linkLayerEthernet, GIDIndex: 3},
	}
	cfg := plan{perftestPort: 18525, messageBytes: 1 << 20, qps: 4, bwSeconds: 40, latIters: 5000}
	for _, args := range [][]string{bwArgs(p, cfg, "10.0.0.1"), latArgs(p, cfg, "10.0.0.1")} {
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--use_cuda_bus_id=0000:18:00.0 --use_cuda_dmabuf") {
			t.Errorf("missing the CUDA device and dma-buf flags, in order, in %q", joined)
		}
	}
	if !strings.Contains(strings.Join(bwArgs(p, cfg, ""), " "), "--report_gbits") {
		t.Error("bwArgs must always pass --report_gbits")
	}
	// perftest v4.5 refuses ib_write_lat with CUDA; send latency is the
	// device-memory ping-pong it supports.
	if got := latArgs(p, cfg, "")[0]; got != "ib_send_lat" {
		t.Errorf("latency tool = %q, want ib_send_lat", got)
	}
}
