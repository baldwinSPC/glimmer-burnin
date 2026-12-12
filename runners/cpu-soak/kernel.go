// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// kernelIterations is the inner loop of one kernel call: long enough that the
// per-call bookkeeping (one atomic add) is noise, short enough that a window
// boundary is never more than a fraction of a millisecond late on any core.
const kernelIterations = 1 << 16

// kernel is one unit of checked work: a xorshift64 integer stream feeding a
// chain of fused multiply-adds. Both halves are exact — xorshift is pure
// integer arithmetic and math.FMA rounds once by definition, in hardware or in
// software — so the same seed gives the same answer on every correct core, and
// any difference is the core, not the arithmetic.
//
// It starts from the seed every call, so the float chain never grows without
// bound however long the soak runs.
func kernel(seed uint64) uint64 {
	x := seed | 1
	f := 1.0
	for i := 0; i < kernelIterations; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		f = math.FMA(f, 1.0000001, float64(x&0xffff)*1e-12)
	}
	return x ^ math.Float64bits(f)
}

// seedFor gives each worker its own input, so the workers do not all compute
// the one number a single faulty cache line could hold.
func seedFor(worker int) uint64 {
	return 0x9E3779B97F4A7C15 * uint64(worker+1)
}

type result struct {
	// windows are the iterations completed across every worker in each COMPLETE
	// window, in order. The partial window the deadline cuts is not timed.
	windows        []uint64
	iterations     uint64
	miscompares    uint64
	firstBadWorker int
	elapsed        time.Duration
}

// soak runs workers goroutines for duration, timing complete windows. k is the
// kernel, a parameter so a test can hand it a core that lies.
//
// The references are computed ONCE, before any worker starts, on the calling
// goroutine. A fault there makes every worker disagree, which reads as a
// failing part — the right answer, since some core produced it.
func soak(workers int, duration, window time.Duration, k func(uint64) uint64) result {
	refs := make([]uint64, workers)
	for w := range refs {
		refs[w] = k(seedFor(w))
	}

	var (
		done     atomic.Bool
		iters    atomic.Uint64
		bad      atomic.Uint64
		firstBad atomic.Int64
		wg       sync.WaitGroup
	)
	firstBad.Store(-1)
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			seed, want := seedFor(w), refs[w]
			for !done.Load() {
				if k(seed) != want {
					bad.Add(1)
					firstBad.CompareAndSwap(-1, int64(w))
				}
				iters.Add(1)
			}
		}(w)
	}

	var res result
	deadline := start.Add(duration)
	last := uint64(0)
	for next := start.Add(window); !next.After(deadline); next = next.Add(window) {
		time.Sleep(time.Until(next))
		now := iters.Load()
		res.windows = append(res.windows, now-last)
		last = now
	}
	time.Sleep(time.Until(deadline))
	done.Store(true)
	wg.Wait()

	res.elapsed = time.Since(start)
	res.iterations = iters.Load()
	res.miscompares = bad.Load()
	res.firstBadWorker = int(firstBad.Load())
	return res
}

// floorPct is the worst window as a percentage of the best. It needs two
// windows and a best above zero; otherwise there is no floor to report.
func floorPct(windows []uint64) (float64, bool) {
	if len(windows) < 2 {
		return 0, false
	}
	lo, hi := windows[0], windows[0]
	for _, w := range windows[1:] {
		lo = min(lo, w)
		hi = max(hi, w)
	}
	if hi == 0 {
		return 0, false
	}
	return 100 * float64(lo) / float64(hi), true
}
