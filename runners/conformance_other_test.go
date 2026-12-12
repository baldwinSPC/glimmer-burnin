// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !unix

package runners

import (
	"os"
	"syscall"
)

var sigterm os.Signal = os.Interrupt

func newProcessGroup() *syscall.SysProcAttr { return nil }

func killProcessGroup(int) {}
