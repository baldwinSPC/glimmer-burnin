// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// n blocks of 1 MB that each take d.
func blocks(n int, d time.Duration) latencies {
	l := make(latencies, n)
	for i := range l {
		l[i] = d
	}
	return l
}

func TestSteadyStateIsTheLastThirdNotTheCacheFilledStart(t *testing.T) {
	// 6 s at 1000 MB/s (a fast cache), then 6 s at 200 MB/s (cache full).
	lat := append(blocks(6000, time.Millisecond), blocks(1200, 5*time.Millisecond)...)
	mean, cov, ok := steadyState(lat, 1_000_000)
	if !ok {
		t.Fatal("no steady state from 12 seconds of writing")
	}
	if math.Abs(mean-200) > 2 {
		t.Errorf("steady state = %.1f MB/s, want about 200 and not the 600 average", mean)
	}
	if cov > 0.02 {
		t.Errorf("cov = %.3f for a perfectly flat tail", cov)
	}
}

func TestAnUnevenTailHasAHighCoefficientOfVariation(t *testing.T) {
	// Last third alternates 100 and 300 MB/s windows.
	lat := blocks(6000, time.Millisecond)
	for i := 0; i < 6; i++ {
		if i%2 == 0 {
			lat = append(lat, blocks(100, 10*time.Millisecond)...)
		} else {
			lat = append(lat, blocks(300, 3333*time.Microsecond)...)
		}
	}
	mean, cov, ok := steadyState(lat, 1_000_000)
	if !ok || cov < 0.3 {
		t.Errorf("mean %.1f cov %.3f ok %v, want a large cov", mean, cov, ok)
	}
}

func TestAShortWriteHasNoSteadyStateRatherThanTheCachesFigure(t *testing.T) {
	if _, _, ok := steadyState(blocks(3000, time.Millisecond), 1_000_000); ok {
		t.Error("a 3 s write reported a steady state")
	}
	if _, _, ok := steadyState(nil, 1_000_000); ok {
		t.Error("no samples reported a steady state")
	}
}

func TestAStalledWindowCountsAsZeroThroughput(t *testing.T) {
	lat := append(blocks(6000, time.Millisecond), blocks(1, 3*time.Second)...)
	lat = append(lat, blocks(1000, time.Millisecond)...)
	_, cov, ok := steadyState(lat, 1_000_000)
	if !ok || cov == 0 {
		t.Errorf("cov = %v ok = %v: a 3 s stall in the tail is variation", cov, ok)
	}
}

func TestSustainedSizeIsAFractionOfFreeSpaceAboveTheReserve(t *testing.T) {
	const gib = 1 << 30
	if got := sustainedBytes(102*gib, 50, 1<<20); got != 50*gib {
		t.Errorf("50%% of 100 GiB above the reserve = %d, want %d", got, 50*gib)
	}
	if got := sustainedBytes(2*gib, 50, 1<<20); got != 0 {
		t.Errorf("a volume at the reserve got %d bytes", got)
	}
	if got := sustainedBytes(1*gib, 90, 1<<20); got != 0 {
		t.Errorf("a volume below the reserve got %d bytes: the subtraction underflowed", got)
	}
	if got := sustainedBytes(12*gib, 90, 4<<20); got%(4<<20) != 0 || got != 9*gib {
		t.Errorf("got %d, want 9 GiB in whole blocks", got)
	}
	// Whatever the percentage, the write fits with the reserve to spare.
	for _, free := range []uint64{3 * gib, 50 * gib, 4000 * gib} {
		if n := sustainedBytes(free, maxFillPct, 1<<20); spaceCheck(free, n) != nil && n != 0 {
			t.Errorf("%d bytes from %d free is refused by the space check", n, free)
		}
	}
}

func TestMeasureDirSizesTheWriteFromFreeSpaceInSustainedMode(t *testing.T) {
	buffered(t)
	orig := freeSpace
	freeSpace = func(string) (uint64, error) { return 2<<30 + 8<<20, nil } // 8 MiB above the reserve
	t.Cleanup(func() { freeSpace = orig })
	onADisk(t)

	cfg := measureConfig()
	cfg.fillPct = 50
	o := measureDir(t.TempDir(), cfg, 3*time.Second)
	if o.code != exitPass {
		t.Fatalf("code %d: %s", o.code, o.msg)
	}
	if o.write.bytes != 4<<20 {
		t.Errorf("wrote %d, want 4 MiB: half of the 8 MiB above the reserve", o.write.bytes)
	}

	freeSpace = func(string) (uint64, error) { return 1 << 30, nil }
	if o := measureDir(t.TempDir(), cfg, time.Second); o.code != exitError || o.write.bytes != 0 {
		t.Errorf("a volume under the reserve: code %d bytes %d (%s)", o.code, o.write.bytes, o.msg)
	}
}

func TestSteadyStateIsReportedAsTheWorstDirectoryAndOmittedIfAnyLacksIt(t *testing.T) {
	a := outcome{dir: "/a", steady: some(900.0), steadyCov: some(0.05)}
	b := outcome{dir: "/b", steady: some(400.0), steadyCov: some(0.30)}
	out := captureStdout(t, func() { reportAll([]outcome{a, b}) })
	if !strings.Contains(out, "writeSteadyStateMBs=400.000\n") || !strings.Contains(out, "writeSteadyStateCov=0.300\n") {
		t.Errorf("not the worst drive's figures:\n%s", out)
	}
	out = captureStdout(t, func() { reportAll([]outcome{a, {dir: "/b"}}) })
	if strings.Contains(out, "writeSteady") {
		t.Errorf("a steady state was reported for a node where one drive has none:\n%s", out)
	}
}

// A mountinfo with a pod's usual mix of mounts: the overlay root, kubelet's
// bind mounts of node files, a hostPath scratch volume on nvme1, a read-only
// mount on nvme2, a second namespace, a partition, and a device that is not in
// /sys/block.
const mountinfoFixture = `1 0 0:50 / / rw,relatime - overlay overlay rw,lowerdir=/x
2 1 259:2 /var/lib/kubelet/pods/x/etc-hosts /etc/hosts rw,relatime - ext4 /dev/nvme0n1p2 rw
3 1 259:2 /var/lib/kubelet/pods/x/volumes /var/lib/kubelet/pods/x/volumes rw,relatime - ext4 /dev/nvme0n1p2 rw
4 1 259:3 /scratch /mnt/scratch rw,relatime - xfs /dev/nvme1n1 rw
5 1 259:3 /scratch/deep /mnt/scratch/deep rw,relatime - xfs /dev/nvme1n1 rw
6 1 259:4 / /mnt/ro ro,relatime - ext4 /dev/nvme2n1 ro
7 1 259:5 / /mnt/with\040space rw,relatime - ext4 /dev/nvme10n1p1 rw
8 1 8:1 / /mnt/sata rw,relatime - ext4 /dev/sda1 rw
9 1 259:9 / /mnt/ghost rw,relatime - ext4 /dev/nvme9n1 rw
10 1 0:60 / /dev/shm rw - tmpfs shm rw
11 1 259:3 /f /mnt/afile rw,relatime - xfs /dev/nvme1n1 rw
`

func discoverFixture(t *testing.T, namespaces ...string) []string {
	t.Helper()
	root := t.TempDir()
	sys := filepath.Join(root, "block")
	for _, ns := range namespaces {
		if err := os.MkdirAll(filepath.Join(sys, ns), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mi := filepath.Join(root, "mountinfo")
	if err := os.WriteFile(mi, []byte(mountinfoFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	isDir := func(p string) bool { return p != "/mnt/afile" }
	return discoverNVMeDirs(mi, sys, isDir)
}

func TestDiscoveryFindsOneWritableMountPerLocalNVMeNamespace(t *testing.T) {
	got := discoverFixture(t, "nvme0n1", "nvme1n1", "nvme2n1", "nvme10n1", "sda")
	want := "/mnt/scratch|/mnt/with space"
	if strings.Join(got, "|") != want {
		t.Errorf("discovered %q, want %q:\n"+
			"- the kubelet's bind mounts from nvme0n1 are not scratch space\n"+
			"- nvme1n1 has several mounts and one is chosen\n"+
			"- the read-only nvme2n1, the SATA disk, a file mount and a namespace missing from /sys/block are not candidates",
			strings.Join(got, "|"), want)
	}
}

func TestDiscoveryOfNothingIsNothingNotTheOverlay(t *testing.T) {
	if got := discoverFixture(t); len(got) != 0 {
		t.Errorf("no NVMe namespaces but found %v", got)
	}
	if got := discoverNVMeDirs(filepath.Join(t.TempDir(), "none"), t.TempDir(), isDirectory); len(got) != 0 {
		t.Errorf("no mountinfo but found %v", got)
	}
}

func TestMountLineParsing(t *testing.T) {
	m, ns, ok := parseMountLine("4 1 259:3 /s /mnt/x rw,relatime shared:1 - xfs /dev/nvme3n2p4 rw")
	if !ok || m != "/mnt/x" || ns != "nvme3n2" {
		t.Errorf("got %q %q %v", m, ns, ok)
	}
	for _, bad := range []string{"", "garbage", "4 1 259:3 /s /mnt/x ro - xfs /dev/nvme3n1 ro", "4 1 8:1 / /m rw - ext4 /dev/sda1 rw"} {
		if _, _, ok := parseMountLine(bad); ok {
			t.Errorf("%q parsed as an NVMe mount", bad)
		}
	}
}
