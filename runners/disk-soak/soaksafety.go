// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"path/filepath"
	"strings"
)

// What this soak writes, and where — disk-io's four rules, kept:
//
//  1. NO DECLARED PATH, NO TEST. There is no default directory; without
//     DISK_SOAK_PATH the runner skips.
//  2. IT WRITES ONE FILE, WHICH IT CREATED. O_EXCL on the first pass, so a
//     leftover is a refusal, not an overwrite; later passes reopen the file
//     this run created, and it is removed on every exit path that created it.
//  3. IT LEAVES HEADROOM: the file must fit with a 2 GiB reserve to spare.
//  4. IT READS BACK ONLY WHAT IT WROTE. No site data is ever read.

const soakFileName = ".burnin-disk-soak.tmp"

const soakReserveBytes = 2 << 30

// soakSpaceCheck is rule 3. Written as an addition so an almost-full volume
// cannot underflow into a pass.
func soakSpaceCheck(freeBytes, writeBytes uint64) error {
	if writeBytes == 0 {
		return fmt.Errorf("a zero-length write measures nothing")
	}
	if freeBytes < writeBytes+soakReserveBytes {
		return fmt.Errorf("writing %d bytes would leave less than the %d-byte reserve free (%d available): a "+
			"burn-in must not be the reason a node starts evicting for disk pressure. Point DISK_SOAK_PATH at a "+
			"scratch volume, or lower DISK_SOAK_SIZE_MB", writeBytes, uint64(soakReserveBytes), freeBytes)
	}
	return nil
}

// soakTarget turns the declared directory into the one path this runner may
// write. The file name is a constant, so the directory is the only input.
func soakTarget(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("no directory")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("DISK_SOAK_PATH must be absolute, got %q — a relative path is resolved against "+
			"the container's working directory, which is not a place on the node", dir)
	}
	target := filepath.Join(dir, soakFileName)
	if filepath.Dir(target) != filepath.Clean(dir) {
		return "", fmt.Errorf("refusing to write outside %s", dir)
	}
	return target, nil
}
