// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

// There is no adjtimex off Linux; the clock metrics read n/a.
func readTimex() (state int, status int32, offset int64, ok bool) { return 0, 0, 0, false }
