// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build unix

package runners

import (
	"os"
	"syscall"
)

// sigterm is what a kubelet sends a container it is stopping.
var sigterm os.Signal = syscall.SIGTERM

// newProcessGroup puts a runner under test in its own process group, so the
// fakes it spawned die with it instead of outliving the test.
func newProcessGroup() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

func killProcessGroup(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }
