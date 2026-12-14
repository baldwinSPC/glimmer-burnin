// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"errors"
	"syscall"
)

// prctl(2) machine-check kill policy, from include/uapi/linux/prctl.h:
// https://github.com/torvalds/linux/blob/master/include/uapi/linux/prctl.h
const (
	prMCEKill     = 33 // PR_MCE_KILL
	prMCEKillGet  = 34 // PR_MCE_KILL_GET
	prMCEKillSet  = 1  // PR_MCE_KILL_SET
	prMCEKillLate = 0  // PR_MCE_KILL_LATE
)

// optOutOfEarlyMCEKill asks the kernel never to send this process an
// asynchronous SIGBUS (BUS_MCEERR_AO) for a page that turns bad while the
// region is held untouched.
//
// When memory_failure_early_kill is 1 (a site setting; the default is 0), the
// kernel kills every process that has a newly poisoned page mapped as soon as
// the error is found in the background, for example by a patrol scrub, with
// SIGBUS BUS_MCEERR_AO. The Go runtime treats a kernel-sent SIGBUS as a fault
// on whichever goroutine happened to be running, outside guardFault, so the
// runner would die mid-hold with no verdict. With the late policy the kernel
// only unmaps the page, and the verify pass's read of it raises the
// synchronous BUS_MCEERR_AR that guardFault catches and memfault.go judges.
// Documentation/admin-guide/sysctl/vm.rst (memory_failure_early_kill: "Applications
// can override this setting individually with the PR_MCE_KILL interface") and
// prctl(2) PR_MCE_KILL:
// https://docs.kernel.org/admin-guide/sysctl/vm.html#memory-failure-early-kill
// https://man7.org/linux/man-pages/man2/PR_MCE_KILL.2const.html
//
// The policy is per thread, and mm/memory-failure.c picks ANY thread of the
// process whose own policy (or, without one, the sysctl) says early, so it is
// set on every thread with AllThreadsSyscall; threads the runtime creates later
// are cloned from these and inherit it. AllThreadsSyscall refuses in a cgo
// binary; the image is CGO_ENABLED=0, so that refusal is reported, not hidden.
func optOutOfEarlyMCEKill() error {
	_, _, errno := syscall.AllThreadsSyscall6(syscall.SYS_PRCTL, prMCEKill, prMCEKillSet, prMCEKillLate, 0, 0, 0)
	if errno == syscall.ENOTSUP {
		return errMCEKillCgo
	}
	if errno != 0 {
		return errno
	}
	return nil
}

var errMCEKillCgo = errors.New("cannot set the policy on every thread of a cgo binary")

// mceKillPolicy is the calling thread's policy: PR_MCE_KILL_LATE (0),
// PR_MCE_KILL_EARLY (1) or PR_MCE_KILL_DEFAULT (2, follow the sysctl).
func mceKillPolicy() (int, error) {
	r, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prMCEKillGet, 0, 0, 0, 0, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(r), nil
}
