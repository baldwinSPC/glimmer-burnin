package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// sweepExitedContainers removes exited containers that earlier burnin
// sessions started and that no live session will remove: their session was
// SIGKILLed, or the host went down, before it could (#1147 dropped --rm so an
// exit could be inspected). It runs before every run and resume starts a
// container, and is bounded (localrun.SweepLimit, SweepTimeout).
func sweepExitedContainers(ctx context.Context, rt localrun.ExitedContainers) {
	s := localrun.SweepExited(ctx, rt, sessionLive, localrun.SweepLimit)
	for _, r := range s.Removed {
		fmt.Fprintf(os.Stderr, "burnin: removed exited container %s, left by a session that is gone\n", r)
	}
	for _, e := range s.Errors {
		warn("exited containers of earlier sessions were left in place: %s", e)
	}
	if s.More {
		fmt.Fprintf(os.Stderr, "burnin: more exited containers of earlier sessions remain; the next run removes more\n")
	}
}

// lockLabel is the path a container's session-lock label names for the
// directory or file a session locks: absolute and resolved, so a sweep run
// from anywhere probes the same lock.
func lockLabel(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// lockRunFile takes a lock that lives as long as this process for a run with
// no results directory, whose containers then carry its path. It returns ""
// when none could be taken; that run's containers are then never swept.
func lockRunFile(runUID string) (path string, release func()) {
	none := func() {}
	cache, err := os.UserCacheDir()
	if err != nil || runUID == "" {
		return "", none
	}
	dir := filepath.Join(cache, "burnin", "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", none
	}
	file := filepath.Join(dir, runUID+".lock")
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", none
	}
	_ = f.Close()
	path = lockLabel(file)
	unlock, err := lockDir(path)
	if err != nil {
		_ = os.Remove(path)
		return "", none
	}
	return path, func() {
		_ = os.Remove(path)
		unlock()
	}
}
