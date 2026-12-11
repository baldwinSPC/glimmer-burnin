// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	mrand "math/rand/v2"
)

// The data this runner writes, and how the read proves it came back unchanged.
//
// A read pass that only counts bytes certifies a drive that returns the right
// NUMBER of wrong bytes, and corruption on the storage path (a controller, a
// cable, a bad die) is the failure a burn-in exists to find. So the write is
// reproducible: every block is the same seeded pseudo-random body, with a stamp
// of (seed, block index) at its start and end. The read recomputes exactly that
// and compares.
//
//   - Pseudo-random, so a compressing or deduplicating layer cannot shrink the
//     traffic the way it would an all-zero or short-period pattern.
//   - One body, restamped, rather than fresh random per block: generating a
//     megabyte of random data per block would cost about as long as the write
//     does on a fast NVMe and so lower the bandwidth being measured.
//   - The stamp makes every block distinct, so a block returned from the wrong
//     offset, or left over from an earlier run, differs from what is expected.
//
// The seed is per run (runSeed), so stale data from a previous run cannot
// verify against this one.
const stampLen = 16

// runSeed is the seed of this run's data. It is a variable rather than a
// parameter of the passes only so that their signatures, which the safety tests
// and the I/O error handling both build on, stay as they are; run sets it once
// before the first pass.
var runSeed = newSeed()

func newSeed() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on a platform this runs on. A fixed seed
		// would still verify correctly within the run, which is all it is for.
		return 0x9e3779b97f4a7c15
	}
	return binary.LittleEndian.Uint64(b[:])
}

// fillPattern writes the seeded body into buf.
func fillPattern(buf []byte) {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], runSeed)
	copy(key[8:], "glimmer-burnin disk-io pattern")
	_, _ = mrand.NewChaCha8(key).Read(buf) // never returns an error
}

// stampBlock marks buf as block idx of this run. buf must be at least
// 2*stampLen long.
func stampBlock(buf []byte, idx uint64) {
	for _, off := range []int{0, len(buf) - stampLen} {
		binary.LittleEndian.PutUint64(buf[off:], runSeed)
		binary.LittleEndian.PutUint64(buf[off+8:], idx)
	}
}

// firstDifference returns the offset of the first differing byte, or -1.
func firstDifference(got, want []byte) int {
	if bytes.Equal(got, want) {
		return -1
	}
	for i := range got {
		if i >= len(want) || got[i] != want[i] {
			return i
		}
	}
	return len(got)
}
