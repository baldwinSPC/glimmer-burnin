// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"math"
	"time"
)

// Steady-state write throughput.
//
// A short write lands in the drive's SLC cache and the controller's cold
// thermal state, so it measures the best the drive will ever do. What a
// checkpoint-heavy job sees is the figure after the cache is full and the
// controller is warm. The write is therefore split into one-second windows and
// the LAST THIRD of them is summarised: its mean is writeSteadyStateMBs, and its
// coefficient of variation (standard deviation over mean) says how steady that
// was. A drive that still swings by a third in its last third is a drive that
// stalls a step.
//
// The windows are laid out on the cumulative time the write calls took, which
// is the time the device was being asked for data and leaves out the runner's
// own bookkeeping. The trailing partial window is dropped, and fewer than
// minSteadyWindows complete windows is n/a: a figure from a three-second run
// would describe the cache.
const (
	steadyWindow     = time.Second
	minSteadyWindows = 6
)

// steadyState returns the mean MB/s and the coefficient of variation of the
// last third of the write's one-second windows. lat holds one latency per
// block written (not the final flush), each block being block bytes.
func steadyState(lat latencies, block int) (meanMBs, cov float64, ok bool) {
	var windows []float64 // bytes per window
	var t time.Duration
	var cur float64
	next := steadyWindow
	for _, d := range lat {
		t += d
		cur += float64(block)
		for t >= next {
			// A block that straddles windows is credited to the one it ended
			// in: at one-second windows and megabyte blocks the error is a
			// block's worth in a gigabyte.
			windows = append(windows, cur)
			cur = 0
			next += steadyWindow
		}
	}
	if len(windows) < minSteadyWindows {
		return 0, 0, false
	}
	tail := windows[len(windows)-len(windows)/3:]
	var sum float64
	for _, w := range tail {
		sum += w / 1e6 / steadyWindow.Seconds()
	}
	meanMBs = sum / float64(len(tail))
	if meanMBs <= 0 {
		return 0, 0, false
	}
	var ss float64
	for _, w := range tail {
		d := w/1e6/steadyWindow.Seconds() - meanMBs
		ss += d * d
	}
	return meanMBs, math.Sqrt(ss/float64(len(tail))) / meanMBs, true
}
