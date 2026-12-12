// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"syscall"
	"unsafe"
)

const mpolBind = 2

// mbindOS makes the pages of region[off:off+length) come from one NUMA node.
// It must run before the pages are first touched, which is why the region is
// mapped directly rather than allocated by the Go runtime.
func mbindOS(region []byte, off, length int, node int) error {
	words := (node + 2 + 63) / 64
	mask := make([]uintptr, words)
	mask[node/64] |= 1 << (uint(node) % 64)
	// G103: mbind(2) takes the region's and the node mask's addresses.
	if _, _, e := syscall.RawSyscall6(syscall.SYS_MBIND,
		uintptr(unsafe.Pointer(&region[off])), uintptr(length), mpolBind, //nolint:gosec // G103: syscall ABI, see above
		uintptr(unsafe.Pointer(&mask[0])), uintptr(words*64), 0); e != 0 { //nolint:gosec // G103: syscall ABI, see above
		return e
	}
	return nil
}
