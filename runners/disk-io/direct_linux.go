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
	return unprivilegedFree(&st), nil
}

// unprivilegedFree is the arithmetic of freeBytes, apart so a test can hand it
// a statfs answer whose Bavail and Bfree differ (a filesystem with a root
// reserve), which a test host's own scratch volume may not have.
func unprivilegedFree(st *syscall.Statfs_t) uint64 {
	return st.Bavail * uint64(st.Bsize)
}

// sysDevBlock is where the kernel names the block device behind a dev_t.
// sysfs is not namespaced, so a container sees the node's devices here.
const sysDevBlock = "/sys/dev/block"

// sysBlock is where the kernel describes each block device, a loop device's
// backing file among it.
const sysBlock = "/sys/block"

// identifyFS reads what backingCheck needs: the statfs type of the directory's
// filesystem, the device number the directory itself lives on and, when that
// device is a loop device, what its backing file sits on.
//
// Both reads must succeed; a target that cannot be identified is refused rather
// than measured on trust. The /sys lookup of the device's name is best effort:
// it only sharpens the answer (a zram device), and its absence is not taken as
// evidence either way — except for a loop device, which is refused when its
// backing file cannot be followed (fsbacking.go).
func identifyFS(path string) (fsIdentity, error) {
	id, err := identifyOne(path)
	if err != nil {
		return id, err
	}
	if isLoop(id) {
		id.loop = resolveLoop(id, sysBlock, os.ReadFile, identifyOne)
	}
	return id, nil
}

// identifyOne identifies the filesystem a path (a directory, or a loop
// device's backing file) sits on, without following a loop device.
func identifyOne(path string) (fsIdentity, error) {
	var sf syscall.Statfs_t
	if err := syscall.Statfs(path, &sf); err != nil {
		return fsIdentity{}, fmt.Errorf("statfs: %w", err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return fsIdentity{}, fmt.Errorf("stat: %w", err)
	}
	// Dev and Rdev are uint32 on some architectures.
	si := statInfo{magic: uint32(sf.Type), dev: uint64(st.Dev), mode: uint32(st.Mode), rdev: uint64(st.Rdev)}
	return identifyStat(si, sysDevName), nil
}

// sysDevName names the block device behind major:minor from /sys/dev/block,
// or "" when sysfs does not say.
func sysDevName(major, minor uint64) string {
	link, err := os.Readlink(fmt.Sprintf("%s/%d:%d", sysDevBlock, major, minor))
	if err != nil {
		return ""
	}
	return filepath.Base(link)
}
