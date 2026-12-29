// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The per-device half of the applicability decision: what the NVIDIA driver
// says each GPU can do, read by gpudirect-probe (probe/gpudirect_probe.c), and
// the decision that weighs it against the node's peer-memory provider.

// The two GPUDirect paths, as named in logs, messages and the gpudirectPath
// label.
const (
	pathDMABuf  = "dmabuf"
	pathPeermem = "peermem"
)

// pathEnv forces one path instead of the automatic preference. "auto" (the
// default) prefers dma-buf. Forcing is for comparing the two on one node and
// for a stack whose dma-buf registration is broken in a way the driver does not
// report; a forced path a device cannot use is an Error, never a quiet fallback.
const pathEnv = "BURNIN_GPUDIRECT_PATH"

// probeBinary is the probe's name on PATH; the image installs it beside
// ib_write_bw.
const probeBinary = "gpudirect-probe"

// probeDevice is one GPU as the driver describes it.
type probeDevice struct {
	Index int    // CUDA's ordinal, for the log only: devices are chosen by bus ID
	Bus   string // normalised PCI address, dddd:bb:dd.f
	// DMABuf and GDR are the driver's answers: 1 supported, 0 not, -1 not
	// answered.
	DMABuf int
	GDR    int
}

func (d probeDevice) String() string {
	return fmt.Sprintf("%s (cuda %d, dma-buf %s, gpudirect-rdma %s)", d.Bus, d.Index, attest(d.DMABuf), attest(d.GDR))
}

func attest(v int) string {
	switch v {
	case 1:
		return "supported"
	case 0:
		return "not supported"
	}
	return "not reported"
}

type probeResult struct {
	DriverVersion int
	Devices       []probeDevice
}

// errProbe marks a probe that ran and could not answer: the driver was there
// and could not be queried. It is an Error, because the hardware is unjudged.
var errProbe = errors.New("gpudirect-probe could not query the driver")

// runProbe executes the probe. Its output is echoed by the caller.
func runProbe() (probeResult, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, probeBinary)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	out := buf.String()
	if ctx.Err() != nil {
		return probeResult{}, out, fmt.Errorf("%s did not finish within 2m", probeBinary)
	}
	if err != nil {
		return probeResult{}, out, fmt.Errorf("%w: %s: %v (output: %s)", errProbe, probeBinary, err, oneLine(out))
	}
	pr, perr := parseProbe(out)
	return pr, out, perr
}

// parseProbe reads the probe's lines. It is strict: a device line that does not
// parse, or a device count that disagrees with the lines, is an error rather
// than a shorter list, because a GPU dropped here is a GPU never measured.
func parseProbe(out string) (probeResult, error) {
	var pr probeResult
	count := -1
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "error="):
			return probeResult{}, fmt.Errorf("%w: %s", errProbe, strings.TrimPrefix(line, "error="))
		case strings.HasPrefix(line, "driver_api_version="):
			pr.DriverVersion, _ = strconv.Atoi(strings.TrimPrefix(line, "driver_api_version="))
		case strings.HasPrefix(line, "devices="):
			n, err := strconv.Atoi(strings.TrimPrefix(line, "devices="))
			if err != nil || n < 0 {
				return probeResult{}, fmt.Errorf("%w: unreadable device count %q", errProbe, line)
			}
			count = n
		case strings.HasPrefix(line, "device "):
			d, err := parseProbeDevice(strings.TrimPrefix(line, "device "))
			if err != nil {
				return probeResult{}, fmt.Errorf("%w: %v in %q", errProbe, err, line)
			}
			pr.Devices = append(pr.Devices, d)
		}
	}
	if count < 0 {
		return probeResult{}, fmt.Errorf("%w: no device count in its output", errProbe)
	}
	if count != len(pr.Devices) {
		return probeResult{}, fmt.Errorf("%w: it counted %d device(s) and described %d", errProbe, count, len(pr.Devices))
	}
	sort.Slice(pr.Devices, func(i, j int) bool { return pr.Devices[i].Bus < pr.Devices[j].Bus })
	return pr, nil
}

func parseProbeDevice(s string) (probeDevice, error) {
	d := probeDevice{Index: -1, DMABuf: -2, GDR: -2}
	for _, f := range strings.Fields(s) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			return d, fmt.Errorf("field %q is not key=value", f)
		}
		switch k {
		case "index":
			n, err := strconv.Atoi(v)
			if err != nil {
				return d, fmt.Errorf("index %q", v)
			}
			d.Index = n
		case "bus":
			b, ok := normBus(v)
			if !ok {
				return d, fmt.Errorf("bus %q is not a PCI address", v)
			}
			d.Bus = b
		case "dmabuf", "gdr":
			n, err := strconv.Atoi(v)
			if err != nil || n < -1 || n > 1 {
				return d, fmt.Errorf("%s %q", k, v)
			}
			if k == "dmabuf" {
				d.DMABuf = n
			} else {
				d.GDR = n
			}
		}
	}
	if d.Index < 0 || d.Bus == "" || d.DMABuf == -2 || d.GDR == -2 {
		return d, errors.New("missing index, bus, dmabuf or gdr")
	}
	return d, nil
}

// normBus turns any spelling of a PCI address — CUDA's "0000:18:00.0", NVML's
// "00000000:18:00.0", upper or lower case — into sysfs's "0000:18:00.0".
func normBus(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	parts := strings.Split(s, ":")
	if len(parts) == 2 {
		parts = append([]string{"0"}, parts...)
	}
	if len(parts) != 3 {
		return "", false
	}
	devfn := strings.Split(parts[2], ".")
	if len(devfn) != 2 {
		return "", false
	}
	var n [4]uint64
	for i, p := range []string{parts[0], parts[1], devfn[0], devfn[1]} {
		v, err := strconv.ParseUint(p, 16, 32)
		if err != nil {
			return "", false
		}
		n[i] = v
	}
	if n[0] > 0xffff || n[1] > 0xff || n[2] > 0x1f || n[3] > 7 {
		return "", false
	}
	return fmt.Sprintf("%04x:%02x:%02x.%x", n[0], n[1], n[2], n[3]), true
}

// gpuTarget is a GPU that will be measured, and over which path.
type gpuTarget struct {
	Dev  probeDevice
	Path string
}

// decision is decide's answer. Exit is 0 to proceed, exitSkip or exitError.
type decision struct {
	Measure  []gpuTarget
	Unjudged []probeDevice
	Exit     int
	Reason   string
}

// decide chooses a path for every GPU, or says why the run cannot proceed.
// force is BURNIN_GPUDIRECT_PATH: "", "auto", pathDMABuf or pathPeermem.
func decide(a applicability, pr probeResult, force string) decision {
	switch force {
	case "", "auto", pathDMABuf, pathPeermem:
	default:
		return decision{Exit: exitError, Reason: fmt.Sprintf("%s=%q is not one of auto, %s, %s",
			pathEnv, force, pathDMABuf, pathPeermem)}
	}
	if len(pr.Devices) == 0 {
		return decision{Exit: exitError, Reason: "the NVIDIA driver has bound a GPU on this node (" +
			strings.Join(a.GPUs, ", ") + ") but CUDA enumerates none in this pod — usually " +
			"NVIDIA_DRIVER_CAPABILITIES without \"compute\", or a pod that was not allocated the GPU. " +
			"The GPUDirect path is unjudged"}
	}

	provider := a.hasProvider()
	var d decision
	var broken []string
	for _, dev := range pr.Devices {
		switch {
		case force != pathPeermem && dev.DMABuf == 1:
			d.Measure = append(d.Measure, gpuTarget{Dev: dev, Path: pathDMABuf})
		case force != pathDMABuf && dev.GDR != 0 && provider:
			d.Measure = append(d.Measure, gpuTarget{Dev: dev, Path: pathPeermem})
		case dev.DMABuf == 0 && dev.GDR == 0:
			d.Unjudged = append(d.Unjudged, dev)
		default:
			broken = append(broken, dev.Bus+": "+whyNoPath(dev, provider, force))
		}
	}

	if len(broken) > 0 {
		return decision{Exit: exitError, Reason: fmt.Sprintf(
			"a GPU and an RDMA device are present but %d GPU(s) have no working GPUDirect RDMA path: %s. "+
				"This node can do GPUDirect RDMA and is not set up to; nothing was measured, so it is "+
				"unjudged, not inapplicable", len(broken), strings.Join(broken, "; "))}
	}
	if len(d.Measure) == 0 {
		return decision{Exit: exitSkip, Reason: fmt.Sprintf(
			"the NVIDIA driver attests that no GPU on this node can be a GPUDirect RDMA target "+
				"(CU_DEVICE_ATTRIBUTE_DMA_BUF_SUPPORTED and CU_DEVICE_ATTRIBUTE_GPU_DIRECT_RDMA_SUPPORTED are "+
				"both 0 for %s). On NVIDIA GB10 (DGX Spark) this is ARCHITECTURAL and not a packaging gap — "+
				"the CPU and GPU share one physical memory pool over NVLink-C2C, so there is no separate "+
				"device memory for an HCA to be pointed at. Not applicable, not failed: the fabric itself "+
				"is measured by the ib-write-bw TestKind", busList(d.Unjudged))}
	}
	return d
}

// whyNoPath explains one GPU that should have a path and has none.
func whyNoPath(dev probeDevice, provider bool, force string) string {
	var parts []string
	switch {
	case force == pathPeermem:
		parts = append(parts, pathEnv+"=peermem rules out dma-buf")
	case dev.DMABuf == 0:
		parts = append(parts, "the driver reports no dma-buf support (it needs the NVIDIA open kernel "+
			"modules, 515 or later, and CUDA 11.7 or later)")
	case dev.DMABuf < 0:
		parts = append(parts, "the driver did not report dma-buf support")
	}
	switch {
	case force == pathDMABuf:
		parts = append(parts, pathEnv+"=dmabuf rules out the peer-memory provider")
	case dev.GDR == 0:
		parts = append(parts, "the driver reports no GPUDirect RDMA support for a peer-memory provider")
	case !provider:
		parts = append(parts, "the driver reports GPUDirect RDMA support but no peer-memory provider is "+
			"registered ("+memoryPeersDir+" is empty or absent and nvidia_peermem is not loaded)")
	}
	return strings.Join(parts, "; ")
}

func busList(devs []probeDevice) string {
	b := make([]string, 0, len(devs))
	for _, d := range devs {
		b = append(b, d.Bus)
	}
	return strings.Join(b, ", ")
}

// pathEnvValue reads BURNIN_GPUDIRECT_PATH.
func pathEnvValue() string { return strings.ToLower(strings.TrimSpace(os.Getenv(pathEnv))) }
