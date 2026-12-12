// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"syscall"
	"unsafe"
)

const mpolBind = 2

func nodeMask(ids []int) []uintptr {
	max := 0
	for _, id := range ids {
		if id > max {
			max = id
		}
	}
	// The kernel reads maxnode-1 bits, so ask for a word beyond the highest id.
	words := (max + 2 + 63) / 64
	mask := make([]uintptr, words)
	for _, id := range ids {
		mask[id/64] |= 1 << (uint(id) % 64)
	}
	return mask
}

// bindThreadToNodeOS sets the CALLING OS THREAD's memory policy to the node and,
// when the node has CPUs, its affinity to them. A child process started from
// this thread inherits both, which is how stressapptest, which has no NUMA flag
// this runner can rely on, is made to allocate and run on one node. The caller
// must have called runtime.LockOSThread and must never unlock it, so the thread
// is discarded with the goroutine instead of carrying the policy into others.
func bindThreadToNodeOS(n numaNode) error {
	mask := nodeMask([]int{n.id})
	if _, _, e := syscall.RawSyscall(syscall.SYS_SET_MEMPOLICY, mpolBind,
		uintptr(unsafe.Pointer(&mask[0])), uintptr(len(mask)*64)); e != 0 { //nolint:gosec // G103: syscall ABI takes the node mask's address
		return e
	}
	if len(n.cpus) > 0 {
		cm := nodeMask(n.cpus)
		if _, _, e := syscall.RawSyscall(syscall.SYS_SCHED_SETAFFINITY, 0,
			uintptr(len(cm)*8), uintptr(unsafe.Pointer(&cm[0]))); e != 0 { //nolint:gosec // G103: syscall ABI takes the CPU mask's address
			return e
		}
	}
	return nil
}
