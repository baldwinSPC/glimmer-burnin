package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// WriteFixHint is the remedy for a writable hostPath the runner's uid cannot
// write, in one wording for both dispatchers: `burnin run` refuses before
// launch with it, and the operator's hostPath probe fails the attempt with it.
//
// owner is the "uid:gid" the runner runs as. The operator never changes a host
// path's ownership or mode, so the fix is always the site's to make, and
// fsGroup is not one: Kubernetes does not apply it to hostPath volumes.
func WriteFixHint(owner, dir string) string {
	return fmt.Sprintf("Give it to the runner: sudo chown %s %s; or grant a group: sudo chgrp <gid> %s && sudo chmod g+rwx %s, "+
		"and add <gid> to spec.runner.supplementalGroups", owner, dir, dir, dir)
}

// HostPathProbeExit is the exit code of `burnin hostpath-probe` when a
// directory could not be written. The operator reads it from the probe init
// container's status, so a probe that failed for any other reason (a bad
// argument, an image that would not start) is not taken for it.
const HostPathProbeExit = 3

// ProbeWritable creates and removes one file under dir, as whoever calls it.
// O_EXCL, so an existing file is never touched; the name carries the pid so
// two probes never meet. It never changes dir's owner or mode.
func ProbeWritable(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, ".burnin-write-probe-"+strconv.Itoa(os.Getpid())), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}
