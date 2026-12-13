//go:build unix

package main

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// holdLock takes how on dir from a descriptor of its own, as another process
// would, and releases it after d.
func holdLock(t *testing.T, dir string, how int, d time.Duration) {
	t.Helper()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(d); _ = f.Close() }()
}

// A liveness probe that holds the lock for an instant must not make a session
// starting in that instant refuse as if another were running.
func TestASessionWaitsOutALivenessProbe(t *testing.T) {
	dir := t.TempDir()
	for name, how := range map[string]int{"shared probe": syscall.LOCK_SH, "exclusive probe": syscall.LOCK_EX} {
		holdLock(t, dir, how, 200*time.Millisecond)
		unlock, err := lockDir(dir)
		if err != nil {
			t.Fatalf("%s: a lock held for an instant refused a session: %v", name, err)
		}
		unlock()
	}
}

func TestASessionStillRefusesALiveSession(t *testing.T) {
	defer func(d time.Duration) { lockRetry = d }(lockRetry)
	lockRetry = 100 * time.Millisecond
	dir := t.TempDir()
	unlock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := lockDir(dir); err == nil || !strings.Contains(err.Error(), "another burnin session is running") {
		t.Errorf("a second session on a held directory: %v", err)
	}
	if live, err := sessionLive(dir); err != nil || !live {
		t.Errorf("sessionLive of a held directory = %v, %v", live, err)
	}
}

// Probes take a shared lock, so they never refuse one another, and a probe
// never blocks a session for longer than it holds.
func TestLivenessProbesShareTheLock(t *testing.T) {
	dir := t.TempDir()
	holdLock(t, dir, syscall.LOCK_SH, time.Second)
	if live, err := sessionLive(dir); err != nil || live {
		t.Errorf("a probe saw another probe's shared lock as a session: %v, %v", live, err)
	}
}
