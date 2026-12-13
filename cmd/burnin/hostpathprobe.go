package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// runHostPathProbe is `burnin hostpath-probe DIR...`: the operator's init step
// for a runner pod that writes under a hostPath (#1137).
//
// It runs as the runner's uid, gids and supplementalGroups, creates one file in
// each directory and removes it. That is the question the runner's own first
// write asks, asked before the runner is started, so a root-owned scratch
// directory is a clear configuration Error and not a "permission denied" deep
// inside a test. It never changes a directory's owner or mode.
//
// On failure it says which directory and why on stderr, which the kubelet
// carries as the container's termination message, and exits
// runner.HostPathProbeExit.
func runHostPathProbe(args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("hostpath-probe needs at least one directory")
	}
	failed := false
	for _, dir := range args {
		if err := runner.ProbeWritable(dir); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", dir, err)
			failed = true
		}
	}
	if failed {
		return &exitErr{code: runner.HostPathProbeExit}
	}
	return nil
}
