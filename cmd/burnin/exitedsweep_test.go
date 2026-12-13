//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// #1147: a session SIGKILLed, or on a host that crashed, leaves its exited
// containers behind now that they are not started with --rm. The next run's
// sweep, against the stub runtime, removes those whose session lock is free,
// and leaves a live session's exited container, every running container and
// one with no lock label.
func TestTheSweepRemovesOnlyExitedContainersOfSessionsThatAreGone(t *testing.T) {
	state := stubEnv(t, "0")
	rt, err := localrun.NewRuntime("docker")
	if err != nil {
		t.Fatal(err)
	}

	dead, live := lockLabel(t.TempDir()), lockLabel(t.TempDir())
	unlock, err := lockDir(live)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	put := func(file, run, lock string) {
		t.Helper()
		labels := localrun.LabelRunKey() + "=" + run + "\n"
		if lock != "" {
			labels += localrun.LabelSessionLockKey() + "=" + lock + "\n"
		}
		if err := os.WriteFile(filepath.Join(state, file), []byte(labels), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("exited.burnin-dead", "run-dead", dead)
	put("exited.burnin-live", "run-live", live)
	put("running.burnin-live-running", "run-live", live)
	put("running.burnin-dead-running", "run-dead", dead)
	put("exited.burnin-unlabelled", "run-old", "")

	sweepExitedContainers(context.Background(), rt)

	var left []string
	m, _ := filepath.Glob(filepath.Join(state, "*.burnin-*"))
	for _, p := range m {
		left = append(left, filepath.Base(p))
	}
	slices.Sort(left)
	want := []string{"exited.burnin-live", "exited.burnin-unlabelled", "running.burnin-dead-running", "running.burnin-live-running"}
	if !slices.Equal(left, want) {
		t.Errorf("left %q, want %q", left, want)
	}
	b, err := os.ReadFile(filepath.Join(state, "argv"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(c, "kill ") || strings.HasPrefix(c, "rm --force ") {
			t.Errorf("the sweep stopped a container: %q", c)
		}
	}
	// The lock the probe took on the dead session's directory was released.
	if u, err := lockDir(dead); err != nil {
		t.Errorf("the dead session's lock is still held after the sweep: %v", err)
	} else {
		u()
	}
}

// sessionLive opens only a directory or a regular file at an absolute path.
func TestSessionLiveRefusesWhatIsNotALock(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"relative/path", link, filepath.Join(dir, "missing")} {
		if live, err := sessionLive(p); err == nil || live {
			t.Errorf("sessionLive(%q) = %v, %v; want an error", p, live, err)
		}
	}
	if live, err := sessionLive(dir); err != nil || live {
		t.Errorf("sessionLive of an unlocked directory = %v, %v; want not live", live, err)
	}
}

// A run with no results directory locks a file of its own, removed when it
// ends.
func TestARunWithNoResultsDirectoryHoldsALockFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path, release := lockRunFile("0123abcd")
	if path == "" {
		t.Fatal("no lock taken")
	}
	if live, err := sessionLive(path); err != nil || !live {
		t.Errorf("sessionLive of a held run lock = %v, %v; want live", live, err)
	}
	release()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the lock file outlived its run: %v", err)
	}
}
