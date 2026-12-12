// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import "syscall"

func readTimex() (state int, status int32, offset int64, ok bool) {
	var t syscall.Timex // Modes 0: read only
	st, err := syscall.Adjtimex(&t)
	if err != nil {
		return 0, 0, 0, false
	}
	return st, int32(t.Status), int64(t.Offset), true
}
