// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"os"
	"strings"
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
