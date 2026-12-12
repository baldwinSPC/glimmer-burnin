// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"path/filepath"
	"strings"
)

// PCI presence of NVIDIA accelerators.
//
// NVML is how this runner reads NVIDIA counters, and NVML is only there when the
// container runtime injected the driver libraries. A pod that did not get them
// (a default runc runtime and no GPU resource request) sees the same node with
// the GPUs invisible, and "NVML absent" then looks identical to "this is not an
// NVIDIA node". It is not: #600 passed a node carrying four datacenter GPUs
// because the only accelerator the runner could see was an AMD display GPU.
//
// /sys/bus/pci lists the hardware regardless of which driver or runtime is
// present, so it is what tells those two cases apart.

const (
	pciVendorNVIDIA = "0x10de"
	// PCI base class 03 is display; subclass 00 is VGA-compatible and 02 is a
	// 3D controller, which is how datacenter NVIDIA parts enumerate.
	pciClassVGA = "0x0300"
	pciClass3D  = "0x0302"
)

// nvidiaPCIGPUs counts NVIDIA GPU functions on the PCI bus. It reads only what
// the kernel exposes and needs no driver. Zero means none were seen, including
// when the tree could not be read at all.
func nvidiaPCIGPUs(sysfsRoot string) int {
	if sysfsRoot == "" {
		return 0
	}
	devs, err := filepath.Glob(filepath.Join(sysfsRoot, "bus", "pci", "devices", "*"))
	if err != nil {
		return 0
	}
	n := 0
	for _, d := range devs {
		vendor, ok := readSysfsString(filepath.Join(d, "vendor"))
		if !ok || !strings.EqualFold(vendor, pciVendorNVIDIA) {
			continue
		}
		class, ok := readSysfsString(filepath.Join(d, "class"))
		if !ok {
			continue
		}
		class = strings.ToLower(class)
		if strings.HasPrefix(class, pciClassVGA) || strings.HasPrefix(class, pciClass3D) {
			n++
		}
	}
	return n
}

// emitNVIDIAPresence reports NVIDIA GPUs seen on the bus and, when NVML could
// not account for them, makes the node UNJUDGED.
//
// It is never a pass and never "unmeasurable": we did not ask the hardware
// anything, so there is nothing to declare about it. The counters stay omitted
// (the NVML path already contributes nothing without a sample), and the verdict
// becomes Error so the operator records "cannot tell" rather than a clean node.
func emitNVIDIAPresence(out *emitter, pciGPUs int, sample gpuSample) {
	if pciGPUs == 0 {
		return
	}
	out.setInt("nvidia_pci_gpus", int64(pciGPUs))
	if sample.ok() {
		return
	}
	out.unjudge(fmt.Sprintf("%d NVIDIA GPU(s) are present on the PCI bus but NVML could not read them (nvml_status=%s)",
		pciGPUs, sample.status))
}
