// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The README's documented exit 3 had no code path: a missing mount exited 2,
// and a mount whose PCI bus could not be listed exited 0 with
// acceleratorCount=0 — a zero nobody measured. Both are "could not look",
// which the contract makes an Error.
func TestAMissingSysfsMountIsAnErrorNotASkip(t *testing.T) {
	t.Setenv("FINGERPRINT_PROBE_SYSFS", filepath.Join(t.TempDir(), "absent"))
	if got := run(); got != exitError {
		t.Fatalf("exit = %d, want %d (FINGERPRINT_PROBE_ERROR)", got, exitError)
	}
}

func TestAnUnlistablePCIBusIsAnErrorNotZeroAccelerators(t *testing.T) {
	root := t.TempDir() // exists, but holds no bus/pci/devices
	t.Setenv("FINGERPRINT_PROBE_SYSFS", root)
	t.Setenv("FINGERPRINT_PROBE_PROCFS", filepath.Join(root, "proc"))
	if got := run(); got != exitError {
		t.Fatalf("exit = %d, want %d — exit 0 here prints acceleratorCount=0 for a bus nobody read", got, exitError)
	}
}

func TestAReadablePCIBusStillPasses(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "bus", "pci", "devices"), 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINGERPRINT_PROBE_SYSFS", root)
	t.Setenv("FINGERPRINT_PROBE_PROCFS", filepath.Join(root, "proc"))
	if got := run(); got != exitPass {
		t.Fatalf("exit = %d, want %d", got, exitPass)
	}
}
