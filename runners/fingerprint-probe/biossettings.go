// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strconv"
)

// BIOS settings of record (#709): the firmware settings the running OS can
// read back without vendor tools, read-only. Each is a number a profile or a
// manifest can gate (secureBootEnabled Equal 1). Everything else a BIOS setup
// screen holds — power profile, C-states, NUMA-per-socket, PCIe ASPM, memory
// interleave, SR-IOV and Above-4G decoding as configured — is not exposed by
// /sys/class/dmi/id or efivarfs in any vendor-neutral form, so it is NOT
// guessed: biosSettingsNotReadable says so, in one label, with the way to get
// it. The OS-visible effects that do matter are already reported elsewhere
// (smtActive, cpuBoostEnabled, cpuGovernors, numaNodeCount, cmdlineIommuOn).

// efiGlobalVariableGUID is EFI_GLOBAL_VARIABLE, the vendor GUID of the
// standard SecureBoot and SetupMode variables.
const efiGlobalVariableGUID = "8be4df61-93ca-11d2-aa0d-00e098032b8c"

// biosSettingsNotReadableReason is emitted verbatim; it is the answer to "why
// is my BIOS power profile not in the inventory".
const biosSettingsNotReadableReason = "vendor BIOS setup options (power profile, C-states, NUMA per socket, " +
	"PCIe ASPM, memory interleave, SR-IOV, Above-4G decoding) are not exposed read-only by " +
	"/sys/class/dmi/id or efivarfs in a vendor-neutral form; they need the vendor's tool or the " +
	"BMC's Redfish Bios resource (#680)"

func biosSettings(sysfs string) []kv {
	var out []kv
	num := func(k string, v int, ok bool) {
		if ok {
			out = append(out, kv{k, strconv.Itoa(v)})
		} else {
			out = append(out, kv{k, notAvailable})
		}
	}

	// /sys/firmware/efi exists exactly when the kernel was booted by UEFI.
	// Its absence under a readable /sys/firmware is a legacy (CSM) boot.
	firmwareDir := filepath.Join(sysfs, "firmware")
	_, fwErr := os.Stat(firmwareDir)
	_, efiErr := os.Stat(filepath.Join(firmwareDir, "efi"))
	uefi := efiErr == nil
	num("uefiBoot", boolInt(uefi), fwErr == nil)

	// SecureBoot and SetupMode: efivarfs files are a 4-byte attribute word
	// followed by the value, here one byte. Mode 0644 for both on every
	// mainstream kernel, so an unprivileged runner reads them.
	sb, sbOK := efiByte(filepath.Join(firmwareDir, "efi", "efivars", "SecureBoot-"+efiGlobalVariableGUID))
	num("secureBootEnabled", int(sb), uefi && sbOK && sb <= 1)
	sm, smOK := efiByte(filepath.Join(firmwareDir, "efi", "efivars", "SetupMode-"+efiGlobalVariableGUID))
	num("secureBootSetupMode", int(sm), uefi && smOK && sm <= 1)

	// An IOMMU (VT-d, AMD-Vi, SMMU) the firmware enabled and the kernel
	// registered appears under /sys/class/iommu. An empty class directory is
	// a kernel with IOMMU support on a host whose firmware or command line left
	// it off; no directory says nothing.
	if entries, err := os.ReadDir(filepath.Join(sysfs, "class", "iommu")); err == nil {
		num("iommuEnabled", boolInt(len(entries) > 0), true)
	} else {
		num("iommuEnabled", 0, false)
	}

	out = append(out, kv{"biosSettingsNotReadable", biosSettingsNotReadableReason})
	return out
}

func efiByte(path string) (byte, bool) {
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 5 {
		return 0, false
	}
	return b[4], true
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
