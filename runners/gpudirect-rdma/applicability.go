// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// THE APPLICABILITY DECISION LIVES HERE, IN THE RUNNER.
//
// GPUDirect RDMA lets an HCA DMA straight into accelerator memory, bypassing a
// bounce buffer in host RAM. It is not a property of the fabric and not a
// property of the GPU alone. There are two ways an HCA can be handed accelerator
// memory, and this runner looks for both:
//
//   - dma-buf: the GPU exports its memory as a dma-buf and the HCA registers it
//     with ibv_reg_dmabuf_mr (perftest --use_cuda_dmabuf). It needs the NVIDIA
//     open kernel modules (515 or later) and CUDA 11.7 or later, and the driver
//     says whether the device can do it: CU_DEVICE_ATTRIBUTE_DMA_BUF_SUPPORTED.
//     It is PREFERRED: it needs no out-of-band kernel module.
//   - a peer-memory provider registered with the RDMA subsystem
//     (nvidia_peermem), which lets ibv_reg_mr pin device memory directly. The
//     driver says whether the device can be a GPUDirect target at all:
//     CU_DEVICE_ATTRIBUTE_GPU_DIRECT_RDMA_SUPPORTED.
//
// Both attributes are read per device by gpudirect-probe (probe/), the one fact
// this runner cannot read from sysfs. See the GPUDirect RDMA guide
// (docs.nvidia.com/cuda/gpudirect-rdma) and perftest's README.
//
// # Why this is not a controller branch
//
// The reconciler used to carry an `allTargetsGB10` vendor check that skipped
// this test on Sparks. That was the wrong place for it, twice over: it put a
// vendor's part number in a vendor-neutral controller, and it made the answer a
// property of the node's LABELS rather than of the node's DRIVERS. The
// controller branch was deleted so this decision could be made by the only
// component that can actually look: the runner, on the node, at the moment of
// the test.
//
// # Skip, Error, or measure: the three answers and what decides them
//
// With a GPU and an RDMA device both present, each GPU lands in one of three
// places (decide):
//
//   - a working path exists: dma-buf when the driver attests it, otherwise the
//     peer-memory provider when the driver attests GPUDirect RDMA and a
//     provider is registered. The GPU is measured.
//   - the DRIVER attests the device supports NEITHER path (both attributes 0).
//     The device is not a GPUDirect target by design, so it is not judged.
//     When every GPU says so, the run is a Skip. This is GB10 (DGX Spark): CPU
//     and GPU share one physical LPDDR5x pool over NVLink-C2C, there is no
//     separate device memory, and NVIDIA documents GPUDirect RDMA as not
//     supported there. The driver's own answer decides it, not the part number.
//   - anything else is a node whose GPU CAN be a GPUDirect target and has no
//     working path to one: GPUDirect RDMA attested with no provider and no
//     dma-buf, or the driver not answering at all. That is an ERROR (exit 3),
//     not a Skip. It used to be a Skip, and a dma-buf-only stack, or a
//     misconfigured one, read as "not applicable" and certified nothing while
//     looking like an answer (#656).
//
// No GPU at all, or no RDMA device at all, stays a Skip: nothing here to judge.

// memoryPeersDir is the kernel's generic registration point for peer-memory
// providers. nvidia_peermem uses it, and so would any other vendor's provider.
var memoryPeersDir = filepath.Join(FabricSysfsRoot(), "kernel", "mm", "memory_peers")

// nvidiaGPUDir is where the NVIDIA driver publishes one directory per GPU it has
// bound. It is present in a container that was given a GPU by the NVIDIA
// Container Toolkit.
var nvidiaGPUDir = filepath.Join(procRoot(), "driver", "nvidia", "gpus")

// procRoot is /proc unless BURNIN_PROC_ROOT names a fixture tree, and sysfs
// paths are under FabricSysfsRoot (BURNIN_FABRIC_SYSFS): the seams a test uses
// to stage a node with a GPU and a peer-memory provider. A pod never sets
// either, so the runner reads the node itself.
func procRoot() string {
	if v := strings.TrimSpace(os.Getenv("BURNIN_PROC_ROOT")); v != "" {
		return v
	}
	return "/proc"
}

// applicability is the result of looking, in enough detail that a Skip or an
// Error can say what was looked at rather than merely what was concluded.
type applicability struct {
	GPUPresent bool
	// GPUs are the driver's own identifiers for what it found, for the log.
	GPUs []string
	// Providers are the peer-memory providers registered with the kernel.
	Providers []string
	// PeermemModule is true when the nvidia_peermem module is loaded, which is
	// the usual way a provider comes to exist on an NVIDIA node.
	PeermemModule bool
	// Evidence records every path that was consulted and what it said, so a
	// skip is auditable from the pod log alone.
	Evidence []string
}

// noAcceleratorReason is the Skip reason when no NVIDIA accelerator is visible.
func noAcceleratorReason() string {
	return "no NVIDIA accelerator is visible to this pod " +
		"(neither /proc/driver/nvidia/gpus nor /dev/nvidia* is populated) — " +
		"GPUDirect RDMA needs an accelerator to DMA into; the pure-fabric equivalent of this " +
		"test is the ib-write-bw TestKind, which needs no GPU"
}

// hasProvider reports whether a peer-memory provider is available.
func (a applicability) hasProvider() bool { return len(a.Providers) > 0 || a.PeermemModule }

// inspect looks. It never errors: an unreadable path is a "no" with the reason
// recorded. It decides nothing on its own: decide() weighs it against what the
// driver says about each device.
func inspect() applicability {
	var a applicability

	// ── the accelerator ──────────────────────────────────────────────────────
	if entries, err := os.ReadDir(nvidiaGPUDir); err == nil && len(entries) > 0 {
		a.GPUPresent = true
		for _, e := range entries {
			a.GPUs = append(a.GPUs, e.Name()+" ("+gpuModel(filepath.Join(nvidiaGPUDir, e.Name(), "information"))+")")
		}
		a.Evidence = append(a.Evidence, fmt.Sprintf("%s: %d GPU(s) — %s", nvidiaGPUDir, len(entries), strings.Join(a.GPUs, ", ")))
	} else {
		a.Evidence = append(a.Evidence, nvidiaGPUDir+": absent or empty")
	}
	if !a.GPUPresent {
		if devs, _ := filepath.Glob("/dev/nvidia[0-9]*"); len(devs) > 0 {
			a.GPUPresent = true
			a.Evidence = append(a.Evidence, "/dev/nvidia*: "+strings.Join(devs, ", "))
		} else {
			a.Evidence = append(a.Evidence, "/dev/nvidia*: absent")
		}
	}

	// ── the peer-memory provider ─────────────────────────────────────────────
	if entries, err := os.ReadDir(memoryPeersDir); err == nil {
		for _, e := range entries {
			a.Providers = append(a.Providers, e.Name())
		}
		sort.Strings(a.Providers)
		if len(a.Providers) == 0 {
			a.Evidence = append(a.Evidence, memoryPeersDir+": exists but no provider is registered")
		} else {
			a.Evidence = append(a.Evidence, memoryPeersDir+": "+strings.Join(a.Providers, ", "))
		}
	} else {
		a.Evidence = append(a.Evidence, memoryPeersDir+": absent (no provider has ever registered)")
	}

	a.PeermemModule = moduleLoaded("nvidia_peermem") || moduleLoaded("nv_peer_mem")
	if a.PeermemModule {
		a.Evidence = append(a.Evidence, "nvidia_peermem: loaded")
	} else {
		a.Evidence = append(a.Evidence, "nvidia_peermem: not loaded")
	}

	return a
}

// gpuModel reads the driver's own model string. GB10 reports "Unknown" here,
// which is itself worth printing: it is the driver's answer, not a failure to
// read, and a reader who sees it should not go looking for a parse bug.
func gpuModel(informationPath string) string {
	b, err := os.ReadFile(informationPath)
	if err != nil {
		return "model unreadable"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "Model:") {
			m := strings.TrimSpace(strings.TrimPrefix(line, "Model:"))
			if m == "" {
				return "model empty"
			}
			return "model " + m
		}
	}
	return "model not reported"
}

// moduleLoaded reports whether a kernel module is loaded. /proc/modules is read
// rather than /sys/module because a builtin module has no /sys/module entry on
// some kernels, and both are checked for the same reason.
func moduleLoaded(name string) bool {
	if _, err := os.Stat(filepath.Join(FabricSysfsRoot(), "module", name)); err == nil {
		return true
	}
	b, err := os.ReadFile(filepath.Join(procRoot(), "modules"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == name {
			return true
		}
	}
	return false
}
