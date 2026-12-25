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
//   - a filesystem on a loop device is refused unless the loop device's
//     backing file is itself on a real disk (loopCheck, below). Unlike the
//     RAM-disk check this fails closed: a loop device whose backing file
//     cannot be resolved is refused, and so is one whose backing is a block
//     device rather than a file (losetup /dev/loop0 /dev/nvme0n1p3), which is
//     not followed and is named as what it is.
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
	// loop is what sits behind a loop device (resolveLoop); nil when the
	// device is not a loop device, or when nothing followed it.
	loop *loopBacking
	// blockNode is set when the path is itself a block device node, not a
	// file in a filesystem: the kernel name of that device (nvme0n1p3), or
	// its major:minor when /sys/dev/block does not name it. A loop device's
	// backing can be one (losetup /dev/loop0 /dev/nvme0n1p3), and then the
	// statfs type and device number above are /dev's — devtmpfs, which
	// reports tmpfs's magic — and say nothing about the device behind it.
	blockNode string
}

// statInfo is what the platform probe reads about a path with statfs and
// stat, before any of it is interpreted.
type statInfo struct {
	magic uint32 // statfs f_type
	dev   uint64 // st_dev: the device the path lives on
	mode  uint32 // st_mode
	rdev  uint64 // st_rdev: the device a device node stands for
}

// File-type bits of st_mode, from include/uapi/linux/stat.h.
const (
	modeTypeMask  = 0o170000
	modeBlockNode = 0o060000
)

// splitDev decodes a dev_t in the kernel's new_encode_dev layout, as glibc's
// major() and minor() do.
func splitDev(dev uint64) (major, minor uint64) {
	return (dev>>8)&0xfff | (dev>>32)&0xfffff000, dev&0xff | (dev>>12)&0xffffff00
}

// identifyStat interprets a statInfo. devName names the block device behind a
// major:minor from /sys/dev/block, or returns "" when it cannot. Pure apart
// from devName, so every case is testable with injected reads on any platform.
func identifyStat(si statInfo, devName func(major, minor uint64) string) fsIdentity {
	id := fsIdentity{magic: si.magic}
	id.devMajor, id.devMinor = splitDev(si.dev)
	if id.devMajor != 0 {
		id.blockDev = devName(id.devMajor, id.devMinor)
	}
	if si.mode&modeTypeMask == modeBlockNode {
		major, minor := splitDev(si.rdev)
		if id.blockNode = devName(major, minor); id.blockNode == "" {
			id.blockNode = fmt.Sprintf("%d:%d", major, minor)
		}
	}
	return id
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
	if why := notADisk(id); why != "" {
		return fmt.Errorf("%s is on %s%s", dir, why, tail)
	}
	if lb := id.loop; isLoop(id) && lb != nil && lb.err == nil && lb.id.blockNode != "" {
		// Not RAM and not a network, so the tail above would misstate it: the
		// backing's own statfs is /dev's, which is why this is checked first.
		return fmt.Errorf("%s is on %s over %s, a loop device whose backing is the block device %s (%s), "+
			"not a file: a loop device stacked on a block device is not followed, so it is refused rather "+
			"than measured through O_DIRECT on trust. Point the path at a directory on %s itself, mounted "+
			"through spec.runner.hostPaths", dir, fsName(id.magic), id.blockDev, lb.file, lb.id.blockNode, lb.id.blockNode)
	}
	if why := loopCheck(id); why != "" {
		return fmt.Errorf("%s is on %s%s", dir, why, tail)
	}
	return nil
}

// notADisk says why a filesystem is not backed by a block device on this node,
// or "" when it is. The answer reads after "is on ".
func notADisk(id fsIdentity) string {
	switch id.magic {
	case magicTmpfs, magicRamfs:
		return fsName(id.magic) + ", which is RAM-backed (since Linux 6.6 tmpfs accepts O_DIRECT, so " +
			"the open no longer refuses it)"
	case magicOverlay:
		return "overlay, a container filesystem whose upper layer may itself be tmpfs and is not the node's drive"
	}
	if id.devMajor == 0 && !anonymousDevOK[id.magic] {
		return fmt.Sprintf("%s with no block device behind it (device 0:%d)", fsName(id.magic), id.devMinor)
	}
	if ramDisk(id.blockDev) {
		return fmt.Sprintf("%s over %s, a RAM-backed block device", fsName(id.magic), id.blockDev)
	}
	return ""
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
	return digits(rest)
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// A LOOP DEVICE IS ONLY AS MUCH A DISK AS THE FILE BEHIND IT.
//
// ext4 on /dev/loop0 has a real block device number, so every check above
// passes it — but if loop0's backing file sits on tmpfs, O_DIRECT through the
// loop device lands in RAM and is certified as a drive, exactly the failure the
// tmpfs refusal exists to stop. The owner's decision (#242): a loop device is
// refused unless its backing file is on a real disk. So the backing file named
// in /sys/block/loopN/loop/backing_file is identified the same way a target is,
// and the target is refused when that file is on anything notADisk refuses, on
// another loop device, or cannot be resolved at all. Fail closed: a loop device
// whose backing cannot be followed is never measured on trust.
//
// The backing path is the kernel's, in the node's mount namespace. A container
// that cannot see it gets a refusal, not a guess; mounting the node's disk
// directly through spec.runner.hostPaths is the way to measure it.

// loopMajor is LOOP_MAJOR, include/uapi/linux/major.h. A loop partition
// (loop0p1) can also take an extended (blkext) major; its name still says loop.
const loopMajor = 7

// loopBacking is what was found behind a loop device.
type loopBacking struct {
	dev  string // the loop device itself, loop0 (the partition's parent)
	file string // its backing file, as the kernel names it
	id   fsIdentity
	err  error // why the backing could not be identified
}

// loopParent names the loop device a block device belongs to: loop0 for loop0
// and for its partition loop0p1. ok is false for anything that is not a loop
// device.
func loopParent(name string) (parent string, ok bool) {
	rest, ok := strings.CutPrefix(name, "loop")
	if !ok {
		return "", false
	}
	n, part, hasPart := strings.Cut(rest, "p")
	if !digits(n) || (hasPart && !digits(part)) {
		return "", false
	}
	return "loop" + n, true
}

// isLoop says an identity's device is a loop device, by name or, when sysfs
// did not name it, by major number.
func isLoop(id fsIdentity) bool {
	_, named := loopParent(id.blockDev)
	return named || (id.blockDev == "" && id.devMajor == loopMajor)
}

// resolveLoop follows a loop device to the filesystem its backing file sits on.
// read reads a sysfs file under sysBlockDir; identify identifies a path's
// filesystem without following loops (the backing being on another loop device
// is itself a refusal). Pure apart from those two, so it is testable anywhere.
func resolveLoop(id fsIdentity, sysBlockDir string, read func(string) ([]byte, error),
	identify func(string) (fsIdentity, error)) *loopBacking {
	parent, ok := loopParent(id.blockDev)
	if !ok {
		return &loopBacking{dev: fmt.Sprintf("loop device %d:%d", id.devMajor, id.devMinor),
			err: fmt.Errorf("sysfs does not name the device, so its backing file cannot be found")}
	}
	lb := &loopBacking{dev: parent}
	raw, err := read(sysBlockDir + "/" + parent + "/loop/backing_file")
	if err != nil {
		lb.err = fmt.Errorf("reading its backing_file: %w", err)
		return lb
	}
	lb.file = strings.TrimRight(string(raw), "\n")
	switch {
	case lb.file == "":
		lb.err = fmt.Errorf("it has no backing file")
		return lb
	case strings.HasSuffix(lb.file, " (deleted)"):
		lb.err = fmt.Errorf("its backing file %s has been deleted", strings.TrimSuffix(lb.file, " (deleted)"))
		return lb
	case !strings.HasPrefix(lb.file, "/"):
		lb.err = fmt.Errorf("its backing file %q is not an absolute path", lb.file)
		return lb
	}
	if lb.id, err = identify(lb.file); err != nil {
		lb.err = fmt.Errorf("identifying its backing file %s: %w", lb.file, err)
	}
	return lb
}

// loopCheck says why a target on a loop device is not on a disk, or "" when it
// is not a loop device or its backing file is on a real one.
func loopCheck(id fsIdentity) string {
	if !isLoop(id) {
		return ""
	}
	dev := id.blockDev
	if dev == "" {
		dev = fmt.Sprintf("loop device %d:%d", id.devMajor, id.devMinor)
	}
	over := fmt.Sprintf("%s over %s, a loop device", fsName(id.magic), dev)
	lb := id.loop
	switch {
	case lb == nil:
		return over + " whose backing file was not resolved"
	case lb.err != nil:
		return fmt.Sprintf("%s whose backing file could not be resolved (%v)", over, lb.err)
	case isLoop(lb.id):
		return fmt.Sprintf("%s whose backing file %s is on another loop device", over, lb.file)
	}
	if why := notADisk(lb.id); why != "" {
		return fmt.Sprintf("%s whose backing file %s is on %s", over, lb.file, why)
	}
	return ""
}
