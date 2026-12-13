// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// oDirect bypasses the page cache.
//
// It is the whole reason this runner can claim to measure a device. Without it
// a 1 GiB write to a node with 128 GiB of RAM measures memcpy: the numbers come
// back enormous, they look like a healthy NVMe, and a failing drive is
// certified. There is deliberately no fallback — see openDirect.
const oDirect = syscall.O_DIRECT

// directSupported says this platform has the flag at all.
const directSupported = true

// freeBytes is space available to an unprivileged writer.
//
// Bavail, not Bfree: the difference is the root-reserved portion, and this
// runner does not run as root. Using Bfree would let the space check pass on a
// filesystem where the write then fails with ENOSPC — turning a careful refusal
// into a hardware-looking failure.
func freeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// sysDevBlock is where the kernel names the block device behind a dev_t.
// sysfs is not namespaced, so a container sees the node's devices here.
const sysDevBlock = "/sys/dev/block"

// identifyFS reads what backingCheck needs: the statfs type of the directory's
// filesystem and the device number the directory itself lives on.
//
// Both reads must succeed; a target that cannot be identified is refused rather
// than measured on trust. The /sys lookup of the device's name is best effort:
// it only sharpens the answer (a zram device), and its absence is not taken as
// evidence either way.
func identifyFS(path string) (fsIdentity, error) {
	var sf syscall.Statfs_t
	if err := syscall.Statfs(path, &sf); err != nil {
		return fsIdentity{}, fmt.Errorf("statfs: %w", err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return fsIdentity{}, fmt.Errorf("stat: %w", err)
	}
	dev := uint64(st.Dev) // uint32 on some architectures
	id := fsIdentity{
		magic: uint32(sf.Type),
		// The kernel's new_encode_dev layout, as glibc's major() and minor().
		devMajor: (dev>>8)&0xfff | (dev>>32)&0xfffff000,
		devMinor: dev&0xff | (dev>>12)&0xffffff00,
	}
	if id.devMajor != 0 {
		if link, err := os.Readlink(fmt.Sprintf("%s/%d:%d", sysDevBlock, id.devMajor, id.devMinor)); err == nil {
			id.blockDev = filepath.Base(link)
		}
	}
	return id, nil
}
