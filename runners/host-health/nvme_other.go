// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

// readSmartLog exists so the package compiles off Linux, where the NVMe admin
// ioctl does not exist. The runner skips before reaching it.
func readSmartLog(string) ([]byte, error) { return nil, errNotLinux }
