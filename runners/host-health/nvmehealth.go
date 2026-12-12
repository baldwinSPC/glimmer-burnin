// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// NVMe health (#539): the SMART critical-warning bitmask and the media-error
// counter, read at both ends of the observation window, plus the composite
// temperature as evidence.
//
// The reader is nvme.go, nvme_linux.go and nvme_other.go, which are disk-io's
// files copied byte for byte: runners/sharedsource_test.go fails CI when the
// two copies drift, so a fix to the decoder or the ioctl lands in both. The
// metric names, and what an unread controller means for them, are therefore
// disk-io's too: a controller whose log could not be read is not reported as
// zero, and the node-wide value is ABSENT when any controller is unread, so
// one dead drive cannot hide behind a clean one.
//
// The log is an NVMe admin command, which needs CAP_SYS_ADMIN and the
// controller's /dev/nvmeN in the container. The host-health sample's
// privileged, uid 0 recipe supplies both; without it the gated keys are
// omitted and a profile gate on them fails closed.
//
// The one thing host-health adds is n/a. On a node that POSITIVELY has no
// NVMe controller — no controller in /sys/class/nvme and no PCI function of
// the NVM Express class — the two gated keys are declared n/a, so a
// RequiredIfMeasurable gate is not evaluated there. Not being able to tell
// (an unreadable PCI tree, a class file that will not read, an NVMe function
// the nvme driver has not bound) is an omission, not a declaration.

// The two keys this runner gates on; each must read 0.
const (
	keyNVMeCriticalWarning  = "nvmeCriticalWarning"
	keyNVMeMediaErrorsDelta = "nvmeMediaErrorsDelta"
)

// pciClassNVMe is PCI base class 01h (mass storage), subclass 08h
// (non-volatile memory controller), whatever the programming interface.
const pciClassNVMe = 0x0108

// nvmeSample is one end of the window.
type nvmeSample struct {
	drives []driveHealth
	// absent is true only when the node was established to have no NVMe
	// controller at all.
	absent bool
}

// probeNVMe reads every local NVMe controller. Nothing privileged is attempted
// when there is none: readNVMeHealth opens a device node only for a controller
// it found in sysfs.
func probeNVMe(cfg config) nvmeSample {
	read := cfg.readSmartLog
	if read == nil {
		read = readSmartLog
	}
	devRoot := cfg.devRoot
	if devRoot == "" {
		devRoot = nvmeDevRoot
	}
	classDir := filepath.Join(cfg.sysfsRoot, strings.TrimPrefix(nvmeSysRoot, "/sys"))
	ds := readNVMeHealth(classDir, devRoot, read)
	if len(ds) > 0 {
		return nvmeSample{drives: ds}
	}
	return nvmeSample{absent: noNVMeController(cfg.sysfsRoot, classDir)}
}

// noNVMeController reports whether the node positively has no NVMe controller.
func noNVMeController(sysfsRoot, classDir string) bool {
	// A missing class directory is a node without the nvme driver, and a
	// controller readNVMeHealth skipped is NVMe over fabrics, not a local
	// drive; either way the PCI scan below decides. Only a class directory
	// that exists and will not list leaves the question open.
	if _, err := os.ReadDir(classDir); err != nil && !os.IsNotExist(err) {
		return false
	}
	devs, err := os.ReadDir(filepath.Join(sysfsRoot, "bus", "pci", "devices"))
	if err != nil || len(devs) == 0 {
		// A node with no PCI functions at all is not a node this runner can
		// vouch for; an empty tree is a sysfs that is not the host's.
		return false
	}
	for _, d := range devs {
		raw, ok := readSysfsString(filepath.Join(sysfsRoot, "bus", "pci", "devices", d.Name(), "class"))
		if !ok {
			return false
		}
		class, err := strconv.ParseUint(strings.TrimPrefix(raw, "0x"), 16, 32)
		if err != nil {
			return false
		}
		if class>>8 == pciClassNVMe {
			return false
		}
	}
	return true
}

// emitNVMe writes the NVMe metrics. With controllers present they are
// disk-io's, computed over this window; with none, the gated keys are n/a.
func emitNVMe(out *emitter, before, after nvmeSample) {
	if len(after.drives) > 0 {
		for _, m := range nvmeMetrics(before.drives, after.drives) {
			out.set(m.key, m.value)
		}
		return
	}
	if before.absent && after.absent {
		out.set(keyNVMeCriticalWarning, unmeasurableValue)
		out.set(keyNVMeMediaErrorsDelta, unmeasurableValue)
	}
}
