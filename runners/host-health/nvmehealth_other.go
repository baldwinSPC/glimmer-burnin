// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

import "errors"

// errNotLinux is what nvme_other.go's readSmartLog returns: the NVMe admin
// ioctl exists only on Linux. disk-io declares its own; this is host-health's.
var errNotLinux = errors.New("the NVMe SMART log is only read on linux")
