// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// nvmeExt4 is a statfs answer for an ext4 partition on a local NVMe drive.
var nvmeExt4 = fsIdentity{magic: magicExt4, devMajor: 259, devMinor: 2, blockDev: "nvme0n1p2"}

// onADisk makes the target look like a local NVMe drive, for tests that are
// about something other than the filesystem check.
func onADisk(t *testing.T) {
	t.Helper()
	orig := targetFS
	targetFS = func(string) (fsIdentity, error) { return nvmeExt4, nil }
	t.Cleanup(func() { targetFS = orig })
}

// TMPFS TAKES O_DIRECT SINCE LINUX 6.6, SO THE OPEN NO LONGER REFUSES IT.
//
// Observed on a 6.8 kernel: a tmpfs target passed at 9.4M random-read IOPS.
// Every row is an injected statfs result, so the table runs on any platform.
func TestOnlyABlockBackedFilesystemIsMeasured(t *testing.T) {
	cases := []struct {
		name   string
		id     fsIdentity
		refuse string // substring of the refusal; "" means measured
	}{
		{"tmpfs", fsIdentity{magic: magicTmpfs, devMinor: 23}, "RAM-backed"},
		{"ramfs", fsIdentity{magic: magicRamfs, devMinor: 24}, "RAM-backed"},
		// Even with a block device number, tmpfs's own type is decisive.
		{"tmpfs claiming a device", fsIdentity{magic: magicTmpfs, devMajor: 259}, "RAM-backed"},
		{"overlay", fsIdentity{magic: magicOverlay, devMinor: 50}, "overlay"},
		{"nfs", fsIdentity{magic: magicNFS, devMinor: 60}, "no block device behind it"},
		{"fuse", fsIdentity{magic: magicFUSE, devMinor: 61}, "no block device behind it"},
		{"hugetlbfs", fsIdentity{magic: magicHugetlb, devMinor: 62}, "no block device behind it"},
		{"unknown, anonymous device", fsIdentity{magic: 0x12345678, devMinor: 63}, "no block device behind it"},
		{"ext4 on zram", fsIdentity{magic: magicExt4, devMajor: 252, blockDev: "zram0"}, "RAM-backed block device"},
		{"ext4 on brd", fsIdentity{magic: magicExt4, devMajor: 1, blockDev: "ram0"}, "RAM-backed block device"},

		{"ext4 on nvme", nvmeExt4, ""},
		{"xfs on nvme", fsIdentity{magic: magicXFS, devMajor: 259, devMinor: 1, blockDev: "nvme1n1"}, ""},
		{"xfs on lvm", fsIdentity{magic: magicXFS, devMajor: 253, blockDev: "dm-0"}, ""},
		// /sys unreadable: the device number alone says it is a block device.
		{"ext4, device name unknown", fsIdentity{magic: magicExt4, devMajor: 8, devMinor: 1}, ""},
		{"unknown fs on a block device", fsIdentity{magic: 0xf2f52010, devMajor: 8, blockDev: "sda1"}, ""},
		// Block-backed, but their mounts report device major 0 by design.
		{"btrfs subvolume", fsIdentity{magic: magicBtrfs, devMinor: 40}, ""},
		{"zfs dataset", fsIdentity{magic: magicZFS, devMinor: 41}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := backingCheck("/scratch", c.id)
			switch {
			case c.refuse == "" && err != nil:
				t.Errorf("refused a disk: %v", err)
			case c.refuse != "" && err == nil:
				t.Errorf("measured it, want a refusal mentioning %q", c.refuse)
			case c.refuse != "" && !strings.Contains(err.Error(), c.refuse):
				t.Errorf("refusal %q does not say %q", err, c.refuse)
			case err != nil && !strings.Contains(err.Error(), "/scratch"):
				t.Errorf("refusal %q does not name the directory", err)
			case err != nil && !strings.Contains(err.Error(), "O_DIRECT"):
				t.Errorf("refusal %q does not name O_DIRECT", err)
			case err != nil && !strings.Contains(err.Error(), fsName(c.id.magic)):
				t.Errorf("refusal %q does not name the filesystem type %s", err, fsName(c.id.magic))
			}
		})
	}
}

func TestRAMDiskNames(t *testing.T) {
	for name, want := range map[string]bool{
		"zram0": true, "zram12": true, "ram0": true, "ram15": true,
		"": false, "ram": false, "ramoops": false, "nvme0n1": false, "dm-0": false, "sda": false,
	} {
		if got := ramDisk(name); got != want {
			t.Errorf("ramDisk(%q) = %v, want %v", name, got, want)
		}
	}
}

// The runner-level version of the 6.8 finding: buffered opens stand in for a
// tmpfs that accepts O_DIRECT, free space is ample, and the ONLY thing that
// tells this target from a disk is the filesystem check. Without it this run
// passes.
func TestATmpfsTargetIsRefusedEvenThoughItsOpenSucceeds(t *testing.T) {
	buffered(t)
	fakeFree(t)
	for _, id := range []fsIdentity{{magic: magicTmpfs, devMinor: 23}, {magic: magicRamfs, devMinor: 24}} {
		targetFS = func(string) (fsIdentity, error) { return id, nil }

		dir := t.TempDir()
		var o outcome
		out := captureStdout(t, func() {
			o = measureDir(dir, measureConfig(), 3*time.Second)
			report(health(), health(), []outcome{o})
		})
		if o.code != exitError || !strings.Contains(o.msg, "RAM-backed") {
			t.Fatalf("%s: code %d (%s), want an Error refusing a RAM-backed target", fsName(id.magic), o.code, o.msg)
		}
		if o.write.bytes != 0 || o.read.bytes != 0 || o.randRan {
			t.Errorf("%s: the refusal still moved data: %+v", fsName(id.magic), o)
		}
		assertNothingMeasured(t, "the RAM-backed refusal", out)
		if _, err := os.Stat(filepath.Join(dir, fileName)); !os.IsNotExist(err) {
			t.Errorf("%s: the refusal created %s (%v)", fsName(id.magic), fileName, err)
		}
	}
}

// A target that cannot be identified is refused, not measured on trust.
func TestATargetWhoseFilesystemCannotBeReadIsRefused(t *testing.T) {
	buffered(t)
	fakeFree(t)
	targetFS = func(string) (fsIdentity, error) { return fsIdentity{}, os.ErrPermission }

	o := measureDir(t.TempDir(), measureConfig(), 3*time.Second)
	if o.code != exitError || o.write.bytes != 0 || !strings.Contains(o.msg, "could not identify") {
		t.Fatalf("code %d bytes %d (%s), want an Error before any write", o.code, o.write.bytes, o.msg)
	}
}

// Each O_DIRECT refusal the operator meets in practice (a declared path on
// tmpfs, inside the container's own overlay, or on ext4 over a zram device)
// ends the run as an Error (exit 3) with a reason that names O_DIRECT and the
// filesystem type, and nothing measured.
func TestEveryODirectRefusalExitsThreeNamingODirectAndTheFilesystem(t *testing.T) {
	buffered(t)
	fakeFree(t)
	orig := targetFS
	t.Cleanup(func() { targetFS = orig })
	for _, c := range []struct {
		id     fsIdentity
		fsType string
	}{
		{fsIdentity{magic: magicTmpfs, devMinor: 23}, "tmpfs"},
		{fsIdentity{magic: magicOverlay, devMinor: 50}, "overlay"},
		{fsIdentity{magic: magicExt4, devMajor: 252, blockDev: "zram0"}, "ext4 over zram0"},
	} {
		targetFS = func(string) (fsIdentity, error) { return c.id, nil }
		dir := t.TempDir()
		var o outcome
		out := captureStdout(t, func() {
			o = measureDir(dir, measureConfig(), 3*time.Second)
			report(health(), health(), []outcome{o})
		})
		if o.code != exitError || exitError != 3 {
			t.Errorf("%s: code %d, want 3 (Error)", c.fsType, o.code)
		}
		// run() prints o.msg as the DISK_IO_ERROR line; the conformance matrix
		// checks that line from the built binary.
		if !strings.Contains(o.msg, "O_DIRECT") || !strings.Contains(o.msg, "is on "+c.fsType) {
			t.Errorf("%s: the refusal does not name O_DIRECT and the filesystem type: %s", c.fsType, o.msg)
		}
		assertNothingMeasured(t, c.fsType+" refusal", out)
	}
}
