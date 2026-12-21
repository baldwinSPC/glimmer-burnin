// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"os"
	"strings"
	"syscall"
	"testing"
)

// mountedAs answers from /proc/self/mounts, a source independent of statfs,
// what filesystem type is mounted exactly at dir.
func mountedAs(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		t.Skipf("no /proc/self/mounts: %v", err)
	}
	fstype := ""
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == dir {
			fstype = f[2] // the last mount at a point is the visible one
		}
	}
	return fstype
}

// The real probe, against the real tmpfs most Linux hosts mount at /dev/shm.
func TestTheRealProbeRefusesTmpfs(t *testing.T) {
	if mountedAs(t, "/dev/shm") != "tmpfs" {
		t.Skip("/dev/shm is not a tmpfs mount on this host")
	}
	id, err := identifyFS("/dev/shm")
	if err != nil {
		t.Fatal(err)
	}
	if id.magic != magicTmpfs || id.devMajor != 0 {
		t.Errorf("/dev/shm read as %s on %d:%d, want tmpfs on an anonymous device",
			fsName(id.magic), id.devMajor, id.devMinor)
	}
	if err := backingCheck("/dev/shm", id); err == nil || !strings.Contains(err.Error(), "RAM-backed") {
		t.Errorf("/dev/shm was not refused as RAM-backed: %v", err)
	}
}

func TestTheRealProbeReadsAnOrdinaryDirectory(t *testing.T) {
	id, err := identifyFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if id.magic == 0 {
		t.Errorf("statfs reported no filesystem type: %+v", id)
	}
}

// BAVAIL, NOT BFREE: the runner does not run as root, so the root reserve is
// not space it can write. On a filesystem with a reserve, Bfree overstates the
// room by the reserve, the free-space refusal passes, and the write then fails
// with ENOSPC — a careful refusal turned into a hardware-looking failure. The
// test host's own volume may have no reserve to tell the two apart, so the
// statfs answer is built here: 10 GiB free to root, 2 GiB of it reserved.
func TestFreeSpaceIsWhatAnUnprivilegedWriterCanUse(t *testing.T) {
	const bsize = 4096
	st := syscall.Statfs_t{Bsize: bsize, Bfree: 10 << 30 / bsize, Bavail: 8 << 30 / bsize}
	if got, want := unprivilegedFree(&st), uint64(8<<30); got != want {
		t.Errorf("free space = %d bytes, want %d (Bavail x Bsize; Bfree would be %d)", got, want, uint64(10<<30))
	}
}

// An ordinary directory is not on a loop device, and identifyFS does not
// invent a loop backing for it.
func TestTheRealProbeFollowsNoLoopForAnOrdinaryDirectory(t *testing.T) {
	id, err := identifyFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !isLoop(id) && id.loop != nil {
		t.Errorf("a non-loop target carries a loop backing: %+v", id.loop)
	}
	if isLoop(id) && id.loop == nil {
		t.Errorf("the test directory is on a loop device and its backing was not followed: %+v", id)
	}
}
