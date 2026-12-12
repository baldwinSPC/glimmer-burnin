// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"
)

// The ioctl number and the command struct are the kernel's ABI, and a mistake
// in either is an EINVAL on hardware nobody has to hand: pin them to the values
// in <linux/nvme_ioctl.h>.
func TestTheAdminIoctlMatchesTheKernelHeader(t *testing.T) {
	if got := unsafe.Sizeof(nvmeAdminCmd{}); got != 72 {
		t.Errorf("struct nvme_passthru_cmd is 72 bytes, got %d", got)
	}
	if nvmeIoctlAdminCmd != 0xC0484E41 {
		t.Errorf("NVME_IOCTL_ADMIN_CMD = %#x, want 0xC0484E41", uint32(nvmeIoctlAdminCmd))
	}
}

func TestAMissingDeviceNodeIsAnErrorNotAnEmptyLog(t *testing.T) {
	if b, err := readSmartLog(filepath.Join(t.TempDir(), "nvme0")); err == nil || b != nil {
		t.Errorf("read %v from a device node that does not exist", b)
	}
	// A regular file is not an NVMe controller: the ioctl is refused.
	f := filepath.Join(t.TempDir(), "nvme0")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := readSmartLog(f); err == nil || b != nil {
		t.Errorf("read %v through the admin ioctl on a regular file", b)
	}
}
