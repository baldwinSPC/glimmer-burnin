// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command cpu-soak holds every allowed CPU under a CHECKED load for the whole
// test window and reports whether the cores stayed correct and kept their
// throughput while hot.
//
// cpu-bench answers "how fast are these cores"; it takes a median and stops.
// This answers the burn-in question beside it: one worker per CPU in the pod's
// affinity mask runs a deterministic integer and FMA kernel whose answer is
// compared with a reference on every iteration, for as long as the test was
// asked to run. A core that computes a wrong answer once warm is a miscompare;
// a package that throttles or loses a core once hot shows as a worst window
// well below the best one. It is the CPU member a mixed-load stage runs beside
// a GPU soak, a memory stress and a disk soak.
//
// A STANDARD LIBRARY runner, for the licensing reason disk-io gives: the
// obvious tool here, stress-ng, is GPL. metricnames_test.go asserts it imports
// nothing else.
//
// Contract:
//
//	exit 0  CPU_SOAK_PASS                  every iteration matched its reference
//	exit 1  CPU_SOAK_FAIL: <what>          a core computed a wrong answer
//	exit 3  CPU_SOAK_ERROR: <what>         could not measure; unjudged
//
// There is no skip: every node has a CPU.
package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"time"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitError = 3
)

// markerPrefix composes every verdict marker, so the pins_test sweep can find
// the prefix and check the parser recognises what it composes.
const markerPrefix = "CPU_SOAK"

func main() { os.Exit(run()) }

func fin(code int, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	switch code {
	case exitFail:
		fmt.Printf("%s_FAIL: %s\n", markerPrefix, sanitize(msg))
	case exitError:
		fmt.Printf("%s_ERROR: %s\n", markerPrefix, sanitize(msg))
	}
	logf("%s", msg)
	return code
}

func run() int {
	duration := envInt("BURNIN_DURATION_SECONDS", 300)
	// envInt answers a value that is not a positive whole number with the
	// default (and a log line), so window is at least one second here.
	window := envInt("CPU_SOAK_WINDOW_SECONDS", 10)
	// Two windows is the least a floor can be taken over: with one, the worst
	// window IS the best, and the floor would read 100 on any part.
	if duration < 2*window {
		return fin(exitError, "BURNIN_DURATION_SECONDS=%d is shorter than two %d-second windows, so no "+
			"throughput floor could be measured; give the soak a longer window", duration, window)
	}

	// runtime.NumCPU reads the process's affinity mask on Linux, so a pod
	// confined to a cpuset gets one worker per CPU it may actually use, not per
	// CPU the machine has.
	workers := runtime.NumCPU()
	if workers < 1 {
		return fin(exitError, "no CPU in the affinity mask")
	}
	metric("cpuSoakWorkers", strconv.Itoa(workers))
	logf("cpu-soak: %d workers, %ds in %ds windows", workers, duration, window)

	res := soak(workers, time.Duration(duration)*time.Second, time.Duration(window)*time.Second, kernel)
	report(res)

	if res.miscompares > 0 {
		return fin(exitFail, "%d iterations computed an answer that did not match the reference (first on "+
			"worker %d): a core is producing wrong results under sustained load", res.miscompares, res.firstBadWorker)
	}
	if len(res.windows) < 2 {
		return fin(exitError, "only %d complete window(s) were timed, so no throughput floor exists; "+
			"the hardware is unjudged", len(res.windows))
	}
	if res.iterations == 0 {
		return fin(exitError, "no iteration completed, so nothing was measured")
	}
	fmt.Printf("%s_PASS\n", markerPrefix)
	return exitPass
}

// report emits the metrics. A floor is emitted only over at least two windows:
// a floor nobody could take is omitted, never printed as 100.
func report(r result) {
	metric("elapsedS", strconv.FormatFloat(r.elapsed.Seconds(), 'f', 1, 64))
	// Always emitted, including zero: the soak ran and counted none, which is
	// what a gate of `miscompares Equal 0` needs to see to pass a healthy part.
	metric("miscompares", strconv.FormatUint(r.miscompares, 10))
	metric("cpuSoakWindows", strconv.Itoa(len(r.windows)))
	if floor, ok := floorPct(r.windows); ok {
		metric("cpuSoakThroughputFloorPct", strconv.FormatFloat(floor, 'f', 2, 64))
	}
}
