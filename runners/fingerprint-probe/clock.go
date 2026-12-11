// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import "strconv"

// Clock sync (#728). The kernel's own view of whether the clock is disciplined,
// from adjtimex(2) with modes 0, which reads and changes nothing. A node whose
// clock is unsynchronised produces timestamps that cannot be lined up with its
// peers in a report; the runner reports it and a threshold decides.

const (
	timeError = 5      // TIME_ERROR: the clock is not synchronised
	staUnsync = 0x0040 // STA_UNSYNC
	staNano   = 0x2000 // STA_NANO: offset is in nanoseconds, not microseconds
)

// interpretTimex turns the raw adjtimex result into the two metrics. offset is
// as the kernel reports it, in microseconds unless STA_NANO is set.
func interpretTimex(state int, status int32, offset int64) []kv {
	sync := "1"
	if state == timeError || status&staUnsync != 0 {
		sync = "0"
	}
	if offset < 0 {
		offset = -offset
	}
	us := offset
	if status&staNano != 0 {
		us = offset / 1000
	}
	return []kv{{"clockSynchronized", sync}, {"clockOffsetAbsUs", strconv.FormatInt(us, 10)}}
}

func clockMetrics() []kv {
	state, status, offset, ok := readTimex()
	if !ok {
		return []kv{{"clockSynchronized", notAvailable}, {"clockOffsetAbsUs", notAvailable}}
	}
	return interpretTimex(state, status, offset)
}
