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
// check refuses it before the file is created. backingCheck's own table lives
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
