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
// moves — the test pointed at the wrong place — so it is an Error, as the
// README says, and never a Fail (no device was reached) nor a Skip (nothing
// says this node's disks are outside acceptance). tmpfs used to be the example;
// it accepts O_DIRECT since Linux 6.6 and is now refused by type before the
// open (fsbacking.go, backing_test.go).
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
