//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// lockRetry is how long lockDir waits out a lock held by a liveness probe
// before it calls the holder a session; a variable for tests.
var lockRetry = 2 * time.Second

// lockDir takes an exclusive lock on a results directory until unlock is
// called, so two sessions can never burn one soak. The kernel drops it when
// the process ends, however it ends, so a crash or a reboot leaves nothing to
// clean up.
func lockDir(dir string) (unlock func(), err error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	// A probe (sessionLive, from a sweep or "burnin status") holds the lock
	// for an instant; only a lock still held after lockRetry is a session.
	err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	for deadline := time.Now().Add(lockRetry); errors.Is(err, syscall.EWOULDBLOCK) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		_ = d.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another burnin session is running %s; two sessions must not burn the same soak", dir)
		}
		return nil, fmt.Errorf("locking %s: %w", dir, err)
	}
	// The descriptor stays reachable through the closure: the lock lasts as
	// long as it is open, and a collected *os.File would close it.
	var once sync.Once
	return func() { once.Do(func() { _ = d.Close() }) }, nil
}

// sessionLive reports whether a burnin session holds the lock lockDir takes on
// path. It takes a SHARED lock to find out and releases it at once: probes
// never refuse one another, and a session starting on path in that instant
// waits it out in lockDir rather than being refused as if another ran.
//
// The path is a container label, so it is opened only if it is a directory or
// a regular file, not a symlink, and without blocking: a FIFO or a device
// named there is never opened.
func sessionLive(path string) (bool, error) {
	if !filepath.IsAbs(path) {
		return false, fmt.Errorf("%q is not an absolute path", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is neither a directory nor a regular file", path)
	}
	d, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = d.Close() }()
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		return false, fmt.Errorf("locking %s: %w", path, err)
	}
	return false, nil
}

// newSession detaches a child from this terminal and its process group.
func newSession() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

var hangupOnce sync.Once

// survivesHangup keeps a hangup, or a write to a terminal that has gone, from
// ending the process. Both are what a dropped SSH session delivers.
func survivesHangup() {
	hangupOnce.Do(func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGHUP, syscall.SIGPIPE)
		go func() {
			for range c {
			}
		}()
	})
}
