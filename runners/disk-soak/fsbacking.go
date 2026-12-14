// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"strings"
)

// A TARGET THAT IS NOT A DISK IS REFUSED BEFORE ANYTHING IS MEASURED.
//
// This runner used to rely on O_DIRECT for that: tmpfs refused the flag, the
// open failed with EINVAL, and the run was an Error. Linux 6.6 made tmpfs
// accept O_DIRECT. On a 6.8 kernel a tmpfs target then PASSED at RAM speed —
// 9.4 million random-read IOPS, reported as a healthy NVMe. That is the failure
// this runner exists to prevent (memcpy certified as a drive), reached through
// a kernel change rather than a bug here, and nothing about the open told it
// apart from a disk.
//
// So the filesystem is identified first, from statfs and the directory's own
// device number, and anything that is not backed by a block device on this
// node is refused as an Error with nothing measured:
//
//   - tmpfs and ramfs are memory. (devtmpfs reports tmpfs's magic too.)
//   - overlay is a container's own filesystem, or a stack whose upper layer may
//     itself be tmpfs; statfs cannot say which, so it is refused either way.
//     A hostPath mount of the node's disk is never an overlay.
//   - any other filesystem on an ANONYMOUS device (major 0) has no block device
//     behind it at all: NFS, FUSE, 9p, CIFS, ceph, hugetlbfs, proc and the rest.
//     The exceptions are filesystems that are block-backed but give their
//     mounts anonymous device numbers by design (btrfs subvolumes, ZFS,
//     bcachefs); those are named, not guessed.
//   - a filesystem whose block device is a zram or brd RAM disk is memory with
//     a block device's name. Detected from /sys/dev/block when it is readable;
//     when it is not, the device is not refused on that basis alone.
//
// A filesystem this does not recognise but that sits on a real block device
// (f2fs, vfat on removable media, …) is measured: refusing it would be a
// failure mode of its own, and the device number already says it is a disk.
//
// This file is byte-identical in disk-io and disk-soak (sharedsource_test.go).

// statfs f_type values, from include/uapi/linux/magic.h.
const (
	magicTmpfs    = 0x01021994
	magicRamfs    = 0x858458f6
	magicOverlay  = 0x794c7630
	magicExt4     = 0xef53 // ext2, ext3 and ext4 share it
	magicXFS      = 0x58465342
	magicBtrfs    = 0x9123683e
	magicZFS      = 0x2fc12fc1
	magicBcachefs = 0xca451a4e
	magicNFS      = 0x6969
	magicFUSE     = 0x65735546
	magicHugetlb  = 0x958458f6
)

// fsNames names the filesystems a refusal message is likely to mention.
var fsNames = map[uint32]string{
	magicTmpfs:    "tmpfs",
	magicRamfs:    "ramfs",
	magicOverlay:  "overlay",
	magicExt4:     "ext4",
	magicXFS:      "xfs",
	magicBtrfs:    "btrfs",
	magicZFS:      "zfs",
	magicBcachefs: "bcachefs",
	magicNFS:      "nfs",
	magicFUSE:     "fuse",
	magicHugetlb:  "hugetlbfs",
}

// anonymousDevOK are block-backed filesystems whose mounts report device
// major 0 anyway, so a major of 0 is not evidence against them.
var anonymousDevOK = map[uint32]bool{magicBtrfs: true, magicZFS: true, magicBcachefs: true}

// fsIdentity is what the platform probe reads about a target directory: the
// statfs type and the device number of the directory itself.
type fsIdentity struct {
	magic              uint32
	devMajor, devMinor uint64
	// blockDev is the kernel name of the block device behind devMajor:devMinor
	// (nvme0n1p2, zram0, dm-1), or "" when /sys/dev/block does not say.
	blockDev string
}

func fsName(magic uint32) string {
	if n, ok := fsNames[magic]; ok {
		return n
	}
	return fmt.Sprintf("filesystem type 0x%x", magic)
}

// backingCheck refuses a target whose filesystem is not backed by a block
// device on this node. Pure, so every case is testable with an injected statfs
// result on any platform.
func backingCheck(dir string, id fsIdentity) error {
	// Every refusal names O_DIRECT and the filesystem type, so an operator
	// reading one line of a failed run knows what was refused and why: the
	// open would not have stopped it.
	const tail = " — O_DIRECT I/O there would report memory or a network as this node's disk, so it is " +
		"refused. Point the path at a directory on the node's own drive, mounted through spec.runner.hostPaths"
	switch id.magic {
	case magicTmpfs, magicRamfs:
		return fmt.Errorf("%s is on %s, which is RAM-backed (since Linux 6.6 tmpfs accepts O_DIRECT, so "+
			"the open no longer refuses it)%s", dir, fsName(id.magic), tail)
	case magicOverlay:
		return fmt.Errorf("%s is on overlay, a container filesystem whose upper layer may itself be "+
			"tmpfs and is not the node's drive%s", dir, tail)
	}
	if id.devMajor == 0 && !anonymousDevOK[id.magic] {
		return fmt.Errorf("%s is on %s with no block device behind it (device 0:%d)%s",
			dir, fsName(id.magic), id.devMinor, tail)
	}
	if ramDisk(id.blockDev) {
		return fmt.Errorf("%s is on %s over %s, a RAM-backed block device%s",
			dir, fsName(id.magic), id.blockDev, tail)
	}
	return nil
}

// ramDisk says a block device name is compressed RAM (zram) or a brd RAM disk
// (ram0, ram1, …).
func ramDisk(name string) bool {
	if strings.HasPrefix(name, "zram") {
		return true
	}
	rest, ok := strings.CutPrefix(name, "ram")
	if !ok || rest == "" {
		return false
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
