// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// onLoop is ext4 on loop0, with whatever its backing file was found on.
func onLoop(dev string, backing fsIdentity) fsIdentity {
	return fsIdentity{magic: magicExt4, devMajor: loopMajor, blockDev: dev,
		loop: &loopBacking{dev: "loop0", file: "/var/lib/images/scratch.img", id: backing}}
}

// A LOOP DEVICE IS REFUSED UNLESS ITS BACKING FILE IS ON A REAL DISK (#242).
//
// ext4 on /dev/loop0 has a real block device number, so before this check a
// loop device whose backing file sat on tmpfs passed every rule and was
// measured at RAM speed.
func TestALoopDeviceIsOnlyMeasuredWhenItsBackingFileIsOnADisk(t *testing.T) {
	cases := []struct {
		name   string
		id     fsIdentity
		refuse string // substring of the refusal; "" means measured
	}{
		{"backing file on tmpfs", onLoop("loop0", fsIdentity{magic: magicTmpfs, devMinor: 23}), "is on tmpfs, which is RAM-backed"},
		{"backing file on ramfs", onLoop("loop0", fsIdentity{magic: magicRamfs, devMinor: 24}), "is on ramfs"},
		{"backing file on overlay", onLoop("loop0", fsIdentity{magic: magicOverlay, devMinor: 50}), "is on overlay"},
		{"backing file on nfs", onLoop("loop0", fsIdentity{magic: magicNFS, devMinor: 60}), "no block device behind it"},
		{"backing file on zram", onLoop("loop0", fsIdentity{magic: magicExt4, devMajor: 252, blockDev: "zram0"}), "RAM-backed block device"},
		{"backing file on another loop device", onLoop("loop0", fsIdentity{magic: magicExt4, devMajor: loopMajor, blockDev: "loop1"}), "another loop device"},
		{"backing file on an unnamed loop device", onLoop("loop0", fsIdentity{magic: magicExt4, devMajor: loopMajor}), "another loop device"},
		{"partition, backing file on tmpfs", onLoop("loop0p1", fsIdentity{magic: magicTmpfs, devMinor: 23}), "is on tmpfs"},
		{"backing file unresolvable", fsIdentity{magic: magicExt4, devMajor: loopMajor, blockDev: "loop0",
			loop: &loopBacking{dev: "loop0", err: errors.New("no such file")}}, "could not be resolved"},
		{"backing never followed", fsIdentity{magic: magicExt4, devMajor: loopMajor, blockDev: "loop0"}, "not resolved"},
		// /sys did not name it, but major 7 is a loop device: fail closed.
		{"unnamed loop major", fsIdentity{magic: magicExt4, devMajor: loopMajor, devMinor: 3}, "loop device 7:3"},

		{"backing file on nvme", onLoop("loop0", nvmeExt4), ""},
		{"partition, backing file on nvme", onLoop("loop0p1", nvmeExt4), ""},
		{"backing file on a btrfs subvolume", onLoop("loop0", fsIdentity{magic: magicBtrfs, devMinor: 40}), ""},
		{"backing file on lvm", onLoop("loop2", fsIdentity{magic: magicXFS, devMajor: 253, blockDev: "dm-0"}), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := backingCheck("/scratch", c.id)
			switch {
			case c.refuse == "" && err != nil:
				t.Errorf("refused a loop device on a disk: %v", err)
			case c.refuse != "" && err == nil:
				t.Errorf("measured it, want a refusal mentioning %q", c.refuse)
			case c.refuse != "" && !strings.Contains(err.Error(), c.refuse):
				t.Errorf("refusal %q does not say %q", err, c.refuse)
			case err != nil && !strings.Contains(err.Error(), "/scratch is on ext4 over "):
				t.Errorf("refusal %q does not name the directory and the loop device", err)
			case err != nil && !strings.Contains(err.Error(), "O_DIRECT"):
				t.Errorf("refusal %q does not name O_DIRECT", err)
			}
		})
	}
}

func TestLoopDeviceNames(t *testing.T) {
	for name, want := range map[string]string{
		"loop0": "loop0", "loop12": "loop12", "loop0p1": "loop0", "loop3p12": "loop3",
		"": "", "loop": "", "loopx": "", "loop0p": "", "loop0q1": "", "nvme0n1p2": "", "zram0": "",
	} {
		got, ok := loopParent(name)
		if got != want || ok != (want != "") {
			t.Errorf("loopParent(%q) = %q, %v, want %q", name, got, ok, want)
		}
	}
}

// resolveLoop reads the backing file from the parent device's sysfs entry and
// identifies that file; every way of failing to do so is an error, never a
// silent pass.
func TestResolveLoopFollowsTheBackingFile(t *testing.T) {
	sys := map[string]string{
		"/sys/block/loop0/loop/backing_file": "/var/lib/images/scratch.img\n",
		"/sys/block/loop1/loop/backing_file": "/dev/shm/ram.img\n",
		"/sys/block/loop2/loop/backing_file": "/var/lib/images/gone.img (deleted)\n",
		"/sys/block/loop3/loop/backing_file": "\n",
		"/sys/block/loop4/loop/backing_file": "relative.img\n",
		"/sys/block/loop5/loop/backing_file": "/var/lib/images/unreadable.img\n",
	}
	read := func(p string) ([]byte, error) {
		if v, ok := sys[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
	identify := func(p string) (fsIdentity, error) {
		switch {
		case strings.HasPrefix(p, "/dev/shm/"):
			return fsIdentity{magic: magicTmpfs, devMinor: 23}, nil
		case strings.HasSuffix(p, "unreadable.img"):
			return fsIdentity{}, os.ErrPermission
		}
		return nvmeExt4, nil
	}
	resolve := func(dev string, major uint64) *loopBacking {
		return resolveLoop(fsIdentity{magic: magicExt4, devMajor: major, blockDev: dev}, "/sys/block", read, identify)
	}

	if lb := resolve("loop0p1", loopMajor); lb.err != nil || lb.dev != "loop0" ||
		lb.file != "/var/lib/images/scratch.img" || lb.id.blockDev != "nvme0n1p2" {
		t.Errorf("loop0p1: %+v, want loop0's backing file identified on nvme0n1p2", lb)
	}
	if lb := resolve("loop1", loopMajor); lb.err != nil || lb.id.magic != magicTmpfs {
		t.Errorf("loop1: %+v, want its backing file identified on tmpfs", lb)
	}
	for dev, want := range map[string]string{
		"loop2": "deleted",
		"loop3": "no backing file",
		"loop4": "not an absolute path",
		"loop5": "permission denied",
		"loop9": "reading its backing_file",
		"":      "sysfs does not name the device",
	} {
		lb := resolve(dev, loopMajor)
		if lb.err == nil || !strings.Contains(lb.err.Error(), want) {
			t.Errorf("%q: err %v, want one saying %q", dev, lb.err, want)
		}
		if msg := loopCheck(fsIdentity{magic: magicExt4, devMajor: loopMajor, blockDev: dev, loop: lb}); msg == "" {
			t.Errorf("%q: an unresolvable loop device was not refused", dev)
		}
	}
}

// The runner-level version: an ext4 target on a loop device whose backing file
// is on tmpfs is an Error, exit 3, with nothing written and nothing measured.
func TestALoopTargetBackedByTmpfsIsRefusedBeforeAnyWrite(t *testing.T) {
	buffered(t)
	fakeFree(t)
	orig := targetFS
	t.Cleanup(func() { targetFS = orig })
	targetFS = func(string) (fsIdentity, error) {
		return onLoop("loop0", fsIdentity{magic: magicTmpfs, devMinor: 23}), nil
	}

	dir := t.TempDir()
	var o outcome
	out := captureStdout(t, func() {
		o = measureDir(dir, measureConfig(), 3*time.Second)
		report(health(), health(), []outcome{o})
	})
	if o.code != exitError || !strings.Contains(o.msg, "is on ext4 over loop0") ||
		!strings.Contains(o.msg, "is on tmpfs") || !strings.Contains(o.msg, "O_DIRECT") {
		t.Fatalf("code %d (%s), want an Error naming the loop device, tmpfs and O_DIRECT", o.code, o.msg)
	}
	if o.write.bytes != 0 || o.read.bytes != 0 || o.randRan {
		t.Errorf("the refusal still moved data: %+v", o)
	}
	assertNothingMeasured(t, "the loop-over-tmpfs refusal", out)
	if _, err := os.Stat(filepath.Join(dir, fileName)); !os.IsNotExist(err) {
		t.Errorf("the refusal created %s (%v)", fileName, err)
	}
}
