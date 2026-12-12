// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import "testing"

// The real ioctl cannot be tested without a NIC, but it can be exercised for
// safety: on loopback and on a name that does not exist it must return an
// error or data, never panic, and never block.
func TestEthtoolIoctlFailsCleanly(t *testing.T) {
	if _, err := readEthtoolStats("no-such-if0"); err == nil {
		t.Error("statistics for a missing interface returned no error")
	}
	if _, _, err := readEthtoolModule("no-such-if0"); err == nil {
		t.Error("module EEPROM for a missing interface returned no error")
	}
	_, _ = readEthtoolStats("lo")
	_, _, _ = readEthtoolModule("lo")
}
