// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
	"unsafe"
)

// alignment is the buffer, length and offset alignment O_DIRECT requires; 4096
// covers both 512- and 4096-byte logical blocks.
const alignment = 4096

// alignedBuf over-allocates and slices forward to the first 4096-byte boundary.
// unsafe is used only to read the address for that arithmetic.
func alignedBuf(size int) []byte {
	raw := make([]byte, size+alignment)
	//nolint:gosec // read-only address arithmetic, see the comment above
	off := int(uintptr(unsafe.Pointer(&raw[0])) % alignment)
	if off != 0 {
		off = alignment - off
	}
	return raw[off : off+size]
}

// openSoakFile is the seam the tests substitute: O_DIRECT cannot be exercised
// on a developer's machine, and the pass accounting and verification are worth
// testing without it. Production never reassigns it.
var openSoakFile = func(path string, flags int, perm os.FileMode) (*os.File, error) {
	if !directSupported {
		return nil, fmt.Errorf("this platform has no O_DIRECT")
	}
	return os.OpenFile(path, flags|oDirect, perm)
}

// soakNow is the clock the soak loop reads for its deadline checks and its
// timings. Tests substitute a fake one so a pass count does not depend on how
// fast the machine is; production never reassigns it.
var soakNow = time.Now

// fillPattern writes the block's expected contents for one pass. Every 8-byte
// word depends on the pass, the block and the word, so a block the device
// failed to write (stale data from the previous pass), a block written to the
// wrong place, and a flipped bit all read back wrong. Never zero, so a
// compressing or deduplicating layer cannot shrink the traffic away.
func fillPattern(buf []byte, pass, blockIndex int) {
	base := uint64(pass)<<40 ^ uint64(blockIndex)<<16
	for w := 0; w+8 <= len(buf); w += 8 {
		v := (base ^ uint64(w/8)) * 0x9E3779B97F4A7C15
		binary.LittleEndian.PutUint64(buf[w:], v|1)
	}
}

type soakResult struct {
	created, exists bool
	// reached is true once a byte has moved to or from the device: past it an
	// I/O error is a verdict about the part, before it a failure to start.
	reached bool
	// openFailed marks an error from opening the file rather than from moving
	// data: a mount that went away or a permission change is not a failing
	// drive, so it is never a Fail.
	openFailed    bool
	err           error
	passes        int
	ioErrors      int
	verifyErrors  int
	firstBadPass  int
	firstBadBlock int
	writeFloorMBs float64
	readFloorMBs  float64
	elapsed       time.Duration
}

// soak writes and verifies the file pass after pass until the deadline. A pass
// the deadline cuts short is neither timed nor counted. afterWrite, when set,
// runs between a pass's write and its read-back — the tests' way of being a
// device that corrupts what it stored.
func soak(path string, total uint64, block int, deadline time.Time, afterWrite func(pass int)) (res soakResult) {
	start := soakNow()
	defer func() { res.elapsed = soakNow().Sub(start) }()

	wbuf, want, rbuf := alignedBuf(block), make([]byte, block), alignedBuf(block)
	blocks := int(total / uint64(block))

	for pass := 1; ; pass++ {
		flags := os.O_WRONLY
		if pass == 1 {
			flags |= os.O_CREATE | os.O_EXCL
		}
		f, err := openSoakFile(path, flags, 0o600)
		if err != nil {
			if pass == 1 && os.IsExist(err) {
				res.exists = true
				return res
			}
			res.err, res.openFailed = fmt.Errorf("opening for write: %w", err), true
			return res
		}
		if pass == 1 {
			res.created = true
		}

		wStart := soakNow()
		cut := false
		for b := 0; b < blocks; b++ {
			if soakNow().After(deadline) {
				cut = true
				break
			}
			fillPattern(wbuf, pass, b)
			if _, err := f.Write(wbuf); err != nil {
				res.ioErrors++
				_ = f.Close() // the write error being returned is the one that matters
				res.err = fmt.Errorf("writing block %d: %w", b, err)
				return res
			}
			res.reached = true
		}
		if !cut {
			if err := f.Sync(); err != nil {
				res.ioErrors++
				_ = f.Close() // the sync error being returned is the one that matters
				res.err = fmt.Errorf("flushing: %w", err)
				return res
			}
		}
		wElapsed := soakNow().Sub(wStart)
		_ = f.Close() // synced above; the read-back below is what judges the data
		if cut {
			return res
		}
		if afterWrite != nil {
			afterWrite(pass)
		}

		r, err := openSoakFile(path, os.O_RDONLY, 0)
		if err != nil {
			res.err, res.openFailed = fmt.Errorf("opening for read: %w", err), true
			return res
		}
		rStart := soakNow()
		for b := 0; b < blocks; b++ {
			if soakNow().After(deadline) {
				cut = true
				break
			}
			if _, err := io.ReadFull(r, rbuf); err != nil {
				if !errors.Is(err, io.EOF) {
					res.ioErrors++
				}
				_ = r.Close() // read side; the read error being returned is the one that matters
				res.err = fmt.Errorf("reading block %d: %w", b, err)
				return res
			}
			fillPattern(want, pass, b)
			if !bytes.Equal(rbuf, want) {
				if res.verifyErrors == 0 {
					res.firstBadPass, res.firstBadBlock = pass, b
				}
				res.verifyErrors++
			}
		}
		rElapsed := soakNow().Sub(rStart)
		_ = r.Close() // read side
		if cut {
			return res
		}

		res.passes++
		res.writeFloorMBs = floorOf(res.writeFloorMBs, mbs(total, wElapsed))
		res.readFloorMBs = floorOf(res.readFloorMBs, mbs(total, rElapsed))
	}
}

func mbs(n uint64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(n) / 1e6 / d.Seconds()
}

// floorOf keeps the slowest pass; zero means none recorded yet.
func floorOf(cur, next float64) float64 {
	if next <= 0 {
		return cur
	}
	if cur == 0 || next < cur {
		return next
	}
	return cur
}
