// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Partition and virtualisation evidence, read from the same PCI device
// directories the scan already walks.
//
// A burn-in verdict taken in AMD CPX or NPS4, or on a host that has carved its
// cards into SR-IOV virtual functions, describes the mode as much as the part.
// Recording it here puts it in the result next to the identity it qualifies, so
// "this node passed" can later be checked against "in which mode". Judging it —
// refusing a mode the profile did not declare — is host-health's job; this
// runner reads, it does not judge.
//
// What sysfs CANNOT say is recorded nowhere here: NVIDIA's MIG, confidential
// computing and vGPU modes are visible only through the driver (nvidia-smi),
// which this image deliberately does not carry. host-health reads those.

// partitionNone marks a device that exposes no partition file: a part with no
// such partitioning. A placeholder rather than an omission so each list stays
// aligned with pciAddresses.
const partitionNone = "none"

// partitionUnreadable marks a device whose partition file exists and could not
// be read.
const partitionUnreadable = "unknown"

// deviceModes is what one device's sysfs directory says about its mode.
type deviceModes struct {
	computePartition string
	memoryPartition  string
	// virtualFunction is true for an SR-IOV VF: its directory carries a
	// physfn link to the physical function it was carved from.
	virtualFunction bool
	// vfsEnabled is a physical function's sriov_numvfs; known says it was
	// readable at all.
	vfsEnabled int
	vfsKnown   bool
}

func readDeviceModes(sysfsRoot, pciAddress string) deviceModes {
	dir := filepath.Join(sysfsRoot, "bus", "pci", "devices", pciAddress)
	m := deviceModes{
		computePartition: readPartition(filepath.Join(dir, "current_compute_partition")),
		memoryPartition:  readPartition(filepath.Join(dir, "current_memory_partition")),
	}
	if _, err := os.Lstat(filepath.Join(dir, "physfn")); err == nil {
		m.virtualFunction = true
	}
	if raw := readTrimmed(filepath.Join(dir, "sriov_numvfs")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			m.vfsEnabled, m.vfsKnown = n, true
		}
	}
	return m
}

func readPartition(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return partitionNone
		}
		return partitionUnreadable
	}
	v := strings.ToLower(strings.TrimSpace(string(b)))
	if v == "" {
		return partitionUnreadable
	}
	return v
}

// reportModes emits the partition and SR-IOV evidence for the scanned devices.
//
// Each partition list is emitted only when at least one device exposes the
// file, so a node of parts with no partitioning says nothing rather than a row
// of "none". The SR-IOV counts are always emitted alongside a non-empty scan:
// a device with no physfn link is positively not a VF.
func reportModes(sysfsRoot string, devices []device) {
	if len(devices) == 0 {
		return
	}
	var compute, memory []string
	anyCompute, anyMemory := false, false
	vfs, enabled := 0, 0
	for _, d := range devices {
		m := readDeviceModes(sysfsRoot, d.PCIAddress)
		compute = append(compute, m.computePartition)
		memory = append(memory, m.memoryPartition)
		anyCompute = anyCompute || m.computePartition != partitionNone
		anyMemory = anyMemory || m.memoryPartition != partitionNone
		if m.virtualFunction {
			vfs++
		}
		if m.vfsKnown {
			enabled += m.vfsEnabled
		}
	}
	if anyCompute {
		metric("acceleratorComputePartitions", strings.Join(compute, ","))
	}
	if anyMemory {
		metric("acceleratorMemoryPartitions", strings.Join(memory, ","))
	}
	metric("acceleratorVirtualFunctions", strconv.Itoa(vfs))
	metric("acceleratorSriovVfsEnabled", strconv.Itoa(enabled))
}
