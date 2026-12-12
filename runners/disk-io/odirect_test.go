// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// A filesystem that refuses O_DIRECT fails the open with EINVAL before a byte
// moves. That is a directory on tmpfs or an overlay — the test pointed at the
// wrong place — so it is an Error, as the README says, and never a Fail (no
// device was reached) nor a Skip (nothing says this node's disks are outside
// acceptance).
func TestAFilesystemRefusingODirectIsAnError(t *testing.T) {
	fakeFree(t)
	orig := openFile
	openFile = func(path string, flags int, perm os.FileMode) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EINVAL}
	}
	t.Cleanup(func() { openFile = orig })

	o := measureDir(t.TempDir(), measureConfig(), 3*time.Second)
	if o.code != exitError {
		t.Fatalf("code %d (%s), want %d (Error)", o.code, o.msg, exitError)
	}
}
