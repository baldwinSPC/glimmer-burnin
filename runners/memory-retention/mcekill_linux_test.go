// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"errors"
	"runtime"
	"sync"
	"syscall"
	"testing"
)

// After the opt-out, every thread reports the late policy: the one that made
// the call, and threads that other goroutines are locked to, including one
// the runtime has to create afterwards.
func TestOptOutOfEarlyMCEKillSetsLateOnEveryThread(t *testing.T) {
	if err := optOutOfEarlyMCEKill(); err != nil {
		if !errors.Is(err, errMCEKillCgo) {
			t.Fatalf("optOutOfEarlyMCEKill: %v", err)
		}
		// A -race (cgo) test binary cannot use AllThreadsSyscall; the shipped
		// image is CGO_ENABLED=0 and can. Still prove the constants and the
		// call on one thread, which is the part a typo would break.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prMCEKill, prMCEKillSet, prMCEKillLate, 0, 0, 0); errno != 0 {
			t.Fatalf("PR_MCE_KILL_SET late on this thread: %v", errno)
		}
		if got, err := mceKillPolicy(); err != nil || got != prMCEKillLate {
			t.Fatalf("PR_MCE_KILL_GET after setting late: %d, %v; want %d", got, err, prMCEKillLate)
		}
		t.Skipf("test binary links cgo, so the every-thread half is not checked here: %v", err)
	}

	const threads = 8
	var wg sync.WaitGroup
	got := make([]int, threads)
	errs := make([]error, threads)
	for i := range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread() // never unlocked: the thread exits with the goroutine
			got[i], errs[i] = mceKillPolicy()
		}()
	}
	wg.Wait()
	for i := range threads {
		if errs[i] != nil {
			t.Fatalf("thread %d: PR_MCE_KILL_GET: %v", i, errs[i])
		}
		if got[i] != prMCEKillLate {
			t.Errorf("thread %d: policy %d, want PR_MCE_KILL_LATE (%d)", i, got[i], prMCEKillLate)
		}
	}
}
