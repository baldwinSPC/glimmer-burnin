// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureStdout runs f and returns what it printed.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()
	f()
	w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// mi300Node is two AMD parts in CPX/NPS4 beside an NVIDIA card with no
// partition files, plus one SR-IOV virtual function carved from the first.
func mi300Node(t *testing.T) string {
	root := fixture(t, []fixtureDevice{
		{"0000:01:00.0", "0x120000", "0x1002", "0x74a1", "amdgpu"},
		{"0000:02:00.0", "0x120000", "0x1002", "0x74a1", "amdgpu"},
		{"0000:03:00.0", "0x030200", "0x10de", "0x2330", "nvidia"},
		{"0000:03:00.4", "0x030200", "0x10de", "0x2330", "nvidia"},
	})
	dev := func(addr string) string { return filepath.Join(root, "bus", "pci", "devices", addr) }
	for _, addr := range []string{"0000:01:00.0", "0000:02:00.0"} {
		writeFile(t, filepath.Join(dev(addr), "current_compute_partition"), "CPX\n")
		writeFile(t, filepath.Join(dev(addr), "current_memory_partition"), "NPS4\n")
	}
	writeFile(t, filepath.Join(dev("0000:03:00.0"), "sriov_numvfs"), "4\n")
	if err := os.Symlink(dev("0000:03:00.0"), filepath.Join(dev("0000:03:00.4"), "physfn")); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestPartitionAndSRIOVEvidenceIsRecordedPerDevice(t *testing.T) {
	root := mi300Node(t)
	out := captureStdout(t, func() { reportModes(root, scanPCI(root)) })
	for _, want := range []string{
		"acceleratorComputePartitions=cpx,cpx,none,none",
		"acceleratorMemoryPartitions=nps4,nps4,none,none",
		"acceleratorVirtualFunctions=1",
		"acceleratorSriovVfsEnabled=4",
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// A node whose parts have no partitioning says nothing about partitions — a
// row of "none" would read as a mode — and still says positively that none of
// them is a virtual function.
func TestANodeWithoutPartitioningEmitsNoPartitionList(t *testing.T) {
	root := fixture(t, realisticNode)
	out := captureStdout(t, func() { reportModes(root, scanPCI(root)) })
	if strings.Contains(out, "Partitions=") {
		t.Errorf("partition lists emitted for parts with no partition files:\n%s", out)
	}
	if !strings.Contains(out, "acceleratorVirtualFunctions=0\n") {
		t.Errorf("VF count missing:\n%s", out)
	}
}

func TestNoDevicesNoModeEvidence(t *testing.T) {
	if out := captureStdout(t, func() { reportModes(t.TempDir(), nil) }); out != "" {
		t.Errorf("emitted mode evidence with no accelerator: %q", out)
	}
}

func TestAnEmptyPartitionFileIsUnknownNotNone(t *testing.T) {
	root := fixture(t, realisticNode[:1])
	writeFile(t, filepath.Join(root, "bus", "pci", "devices", "0000:01:00.0", "current_compute_partition"), "\n")
	if got := readDeviceModes(root, "0000:01:00.0").computePartition; got != partitionUnreadable {
		t.Errorf("computePartition = %q, want %q", got, partitionUnreadable)
	}
}
