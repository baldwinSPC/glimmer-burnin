// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Since Linux 6.6 tmpfs accepts O_DIRECT, so a soak declared on tmpfs would
// verify RAM for the whole window and report a healthy disk. The filesystem
// check refuses it before the file is created, as it does a loop device whose
// backing file is not on a real disk. backingCheck's own table lives
// in disk-io, which carries the identical fsbacking.go.
func TestASoakOnARAMBackedTargetIsRefusedBeforeAnyWrite(t *testing.T) {
	if !directSupported {
		t.Skip("no O_DIRECT on this platform; run() skips before the target is identified (CI runs it)")
	}
	for _, id := range []fsIdentity{
		{magic: magicTmpfs, devMinor: 23},
		{magic: magicRamfs, devMinor: 24},
		{magic: magicOverlay, devMinor: 50},
		{magic: magicExt4, devMajor: 252, blockDev: "zram0"},
		// A loop device whose backing file is on tmpfs (#242).
		{magic: magicExt4, devMajor: loopMajor, blockDev: "loop0", loop: resolveLoop(
			fsIdentity{magic: magicExt4, devMajor: loopMajor, blockDev: "loop0"}, "/sys/block",
			func(string) ([]byte, error) { return []byte("/dev/shm/scratch.img\n"), nil },
			func(string) (fsIdentity, error) { return fsIdentity{magic: magicTmpfs, devMinor: 23}, nil })},
		// A loop device whose backing file could not be followed: fail closed.
		{magic: magicExt4, devMajor: loopMajor, blockDev: "loop0"},
		// A loop device over a block device (losetup /dev/loop0 /dev/nvme0n1p3):
		// not followed, so refused (#1256). The backing is stat'ed as a device
		// node on /dev's devtmpfs.
		{magic: magicExt4, devMajor: loopMajor, blockDev: "loop0", loop: resolveLoop(
			fsIdentity{magic: magicExt4, devMajor: loopMajor, blockDev: "loop0"}, "/sys/block",
			func(string) ([]byte, error) { return []byte("/dev/nvme0n1p3\n"), nil },
			func(string) (fsIdentity, error) {
				return identifyStat(statInfo{magic: magicTmpfs, dev: 6, mode: 0o060660, rdev: 259<<8 | 3},
					func(uint64, uint64) string { return "nvme0n1p3" }), nil
			})},
	} {
		orig := targetFS
		targetFS = func(string) (fsIdentity, error) { return id, nil }

		dir := t.TempDir()
		t.Setenv("DISK_SOAK_PATH", dir)
		t.Setenv("DISK_SOAK_SIZE_MB", "1")
		t.Setenv("BURNIN_DURATION_SECONDS", "2")
		code := run()
		targetFS = orig

		if code != exitError {
			t.Errorf("%s: exit %d, want %d (Error)", fsName(id.magic), code, exitError)
		}
		if _, err := os.Stat(filepath.Join(dir, soakFileName)); !os.IsNotExist(err) {
			t.Errorf("%s: the refusal created %s (%v)", fsName(id.magic), soakFileName, err)
		}
	}
}
