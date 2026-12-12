// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"reflect"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
)

// tickInterval is how often the hold loop wakes to check for a stop request.
// Coarse enough to cost nothing, fine enough that a signal or a deadline is
// noticed promptly rather than riding out to the next multi-second boundary.
const tickInterval = time.Second

// execResult is what runTest accumulated, across however many patterns
// actually completed before it returned.
type execResult struct {
	patternsCompleted  int
	bitFlips           int64
	bytesFlipped       int64
	firstOffsetValid   bool
	firstOffset        int64
	firstOffsetPattern byte

	// log is the per-pattern series and event log (#755, devlog.go). A
	// pointer so the result stays copyable; allocated by runTest.
	log *devLog
}

// devlogArtifact is the fenced devlog.ndjson, or "" when nothing was logged.
func (r execResult) devlogArtifact() string {
	if r.log == nil || r.log.empty() {
		return ""
	}
	return r.log.render(devlogBudget)
}

// runTest runs planBytes' patterns in order against buf: fill, hold for
// p.holdSeconds while polling stop, then verify. It returns whatever it
// accumulated and, if stop fired before every pattern completed, an error
// naming why — the caller decides what that combination means (decide()),
// since "stopped after finding damage" and "stopped having found nothing yet"
// are different verdicts, not different plumbing.
//
// stop is polled rather than selected on: the hold is already a loop that
// must wake at least once a second to remain responsive, so a tick-and-check
// costs nothing extra and needs no goroutine of its own — which also makes it
// trivial to fake in a test (a stub returning true on whichever call number a
// test wants to simulate an interruption at).
func runTest(buf []byte, p plan, stop func() (string, bool), em *emitter, logf func(string, ...any)) (execResult, error) {
	res := execResult{log: &devLog{}}

	for _, want := range patternBytes {
		if reason, stopped := stop(); stopped {
			return res, stopErr(reason)
		}

		fillStart := time.Now()
		if addr, faulted := fillPatternParallel(buf, want, p.workers); faulted {
			return res, newRegionFault("filling", buf, addr, want)
		}
		logf("pattern %d/%d: filled %d MiB with 0x%02X in %s",
			res.patternsCompleted+1, len(patternBytes), len(buf)/int(mib), want, time.Since(fillStart))

		if !waitOrStop(time.Duration(p.holdSeconds)*time.Second, stop) {
			reason, _ := stop()
			return res, stopErr(reason)
		}

		verifyStart := time.Now()
		vr := verifyPatternParallel(buf, want, p.workers)
		if vr.faulted {
			// Whatever the other workers found still counts: a flip read
			// back wrong before the fault is corruption either way.
			res.bitFlips += vr.bitFlips
			res.bytesFlipped += vr.bytesFlipped
			if vr.firstOffsetValid && !res.firstOffsetValid {
				res.firstOffsetValid, res.firstOffset, res.firstOffsetPattern = true, vr.firstOffset, want
			}
			return res, newRegionFault("verifying", buf, vr.faultAddr, want)
		}
		logf("pattern %d/%d: verified against 0x%02X in %s — %d bit flip(s) in %d byte(s)",
			res.patternsCompleted+1, len(patternBytes), want, time.Since(verifyStart), vr.bitFlips, vr.bytesFlipped)

		res.bitFlips += vr.bitFlips
		res.bytesFlipped += vr.bytesFlipped
		now := time.Now()
		res.log.sample(0, now, map[string]float64{
			"bitFlips": float64(vr.bitFlips), "bytesFlipped": float64(vr.bytesFlipped),
			"verifySeconds": now.Sub(verifyStart).Seconds(),
		})
		if vr.bitFlips > 0 {
			res.log.event(0, now, "bit_flips", devlogf("pattern 0x%02X: %d bit flip(s) in %d byte(s)",
				want, vr.bitFlips, vr.bytesFlipped))
		}
		if vr.firstOffsetValid && !res.firstOffsetValid {
			res.firstOffsetValid = true
			res.firstOffset = vr.firstOffset
			res.firstOffsetPattern = want
		}
		res.patternsCompleted++
		em.int("retention_patterns_completed", int64(res.patternsCompleted))
	}
	return res, nil
}

// waitOrStop holds for d, waking every tickInterval to poll stop. It returns
// false the instant stop reports true, without waiting out the rest of d —
// the hold exists to test the hardware, not to guarantee a fixed wall-clock
// runtime once it is already known there is nothing left to wait for.
func waitOrStop(d time.Duration, stop func() (string, bool)) bool {
	deadline := time.Now().Add(d)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return true
		}
		wait := tickInterval
		if remaining < wait {
			wait = remaining
		}
		time.Sleep(wait)
		if _, stopped := stop(); stopped {
			return false
		}
	}
}

// regionFault is runTest's error when touching the region raised a memory
// fault. On an ECC host that is how an UNCORRECTED memory error ends the
// read: the machine check poisons the page and the kernel sends SIGBUS to the
// process that touches it. Go turns that into a recoverable panic only where
// debug.SetPanicOnFault is on (guardFault), so the runner can still report and
// decide instead of dying without a verdict.
type regionFault struct {
	op      string
	offset  int64 // into the region; -1 when the address is outside it
	addr    uintptr
	pattern byte
}

func newRegionFault(op string, buf []byte, addr uintptr, pattern byte) *regionFault {
	f := &regionFault{op: op, offset: -1, addr: addr, pattern: pattern}
	if len(buf) > 0 {
		base := reflect.ValueOf(buf).Pointer()
		if addr >= base && addr-base < uintptr(len(buf)) {
			f.offset = int64(addr - base)
		}
	}
	return f
}

func (f *regionFault) Error() string {
	where := fmt.Sprintf("at address 0x%x", f.addr)
	if f.offset >= 0 {
		where = fmt.Sprintf("at offset %d (address 0x%x)", f.offset, f.addr)
	}
	return fmt.Sprintf("the runner took a memory fault (SIGBUS or SIGSEGV) %s its own region %s, pattern 0x%02X",
		f.op, where, f.pattern)
}

// guardFault runs fn with a memory fault on this goroutine turned into a
// recoverable panic, and reports the faulting address. Any other panic is not
// ours to swallow and is re-raised.
func guardFault(fn func()) (addr uintptr, faulted bool) {
	prev := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(prev)
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(interface{ Addr() uintptr })
			if !ok {
				panic(r)
			}
			addr, faulted = e.Addr(), true
		}
	}()
	fn()
	return 0, false
}

func stopErr(reason string) error { return &stopError{reason: reason} }

type stopError struct{ reason string }

func (e *stopError) Error() string { return e.reason }

// fillPattern writes value into every byte of buf.
//
// A naive `for i := range buf { buf[i] = value }` is a per-byte store, and on
// a multi-GiB region that is seconds taken out of the hold budget for no
// reason. Doubling copy turns the fill into O(log n) calls to the runtime's
// own memmove: after the first byte is set, each copy doubles how much of buf
// is already correct, so the last copy — the expensive one — is also the
// only one anywhere near buf's full size.
func fillPattern(buf []byte, value byte) {
	if len(buf) == 0 {
		return
	}
	buf[0] = value
	for filled := 1; filled < len(buf); filled *= 2 {
		copy(buf[filled:], buf[:filled])
	}
}

// verifyResult is what one verify pass over the region found.
type verifyResult struct {
	// bitFlips is the total number of bits that read back wrong across the
	// whole region — a byte with two wrong bits counts as two, not one, so
	// this answers "how much damage", not merely "how many bytes".
	bitFlips int64
	// bytesFlipped is how many BYTES contained at least one wrong bit — a
	// coarser, easier-to-reason-about companion to bitFlips (one corrupted
	// byte can carry up to eight flipped bits, and the two numbers answer
	// different questions the way miscompares and sdcDetections do elsewhere
	// in this project's soak engine).
	bytesFlipped int64
	// firstOffsetValid is false when nothing was found, in which case
	// firstOffset is meaningless and must not be reported — a metric printed
	// from a zero value that was never actually a finding is exactly the
	// fabricated-zero this project's runners are built to avoid.
	firstOffsetValid bool
	firstOffset      int64
	// faulted is set when reading the region raised a memory fault; faultAddr
	// is the lowest faulting address. The counts above then cover only what
	// was read before it.
	faulted   bool
	faultAddr uintptr
}

// verifyPattern reads every byte of buf and compares it against want, on as
// many workers as there are CPUs.
func verifyPattern(buf []byte, want byte) verifyResult {
	return verifyPatternParallel(buf, want, 0)
}

// parallelMinBytes is the size below which splitting the region across workers
// costs more than it saves.
const parallelMinBytes = 1 << 20

// chunkBounds splits n bytes into at most `workers` contiguous chunks whose
// boundaries are multiples of 8, so a word compare never straddles two chunks.
// The last chunk absorbs the remainder.
func chunkBounds(n, workers int) [][2]int {
	if workers < 1 {
		workers = runtime.NumCPU()
	}
	if n < parallelMinBytes || workers == 1 {
		return [][2]int{{0, n}}
	}
	out := make([][2]int, 0, workers)
	prev := 0
	for i := 1; i <= workers; i++ {
		hi := n
		if i < workers {
			hi = int(int64(n) * int64(i) / int64(workers))
			hi &^= 7
		}
		if hi > prev {
			out = append(out, [2]int{prev, hi})
			prev = hi
		}
	}
	return out
}

// fillPatternParallel is fillPattern across workers. On a terabyte region the
// single-threaded fill was most of the time the run spent before it could start
// holding, and the first touch of every page happens here. A memory fault in
// any worker is reported, lowest address first, rather than killing the
// runner.
func fillPatternParallel(buf []byte, value byte, workers int) (faultAddr uintptr, faulted bool) {
	chunks := chunkBounds(len(buf), workers)
	if len(chunks) == 1 {
		return guardFault(func() { fillPattern(buf, value) })
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, c := range chunks {
		wg.Add(1)
		go func(part []byte) {
			defer wg.Done()
			if a, f := guardFault(func() { fillPattern(part, value) }); f {
				mu.Lock()
				if !faulted || a < faultAddr {
					faultAddr, faulted = a, true
				}
				mu.Unlock()
			}
		}(buf[c[0]:c[1]])
	}
	wg.Wait()
	return faultAddr, faulted
}

// verifyPatternParallel reads every byte of buf and compares it against want.
//
// Each worker compares eight bytes at a time and only drops to a per-byte
// count for a word that differs, so the common case, a clean word, costs one
// load and one compare. The result is the same as a byte-at-a-time scan: bits
// and bytes are summed across chunks and the first offset is the lowest.
func verifyPatternParallel(buf []byte, want byte, workers int) verifyResult {
	chunks := chunkBounds(len(buf), workers)
	results := make([]verifyResult, len(chunks))
	var wg sync.WaitGroup
	for i, c := range chunks {
		wg.Add(1)
		go func(i, lo, hi int) {
			defer wg.Done()
			if a, f := guardFault(func() { results[i] = verifyRange(buf, want, lo, hi) }); f {
				results[i].faulted, results[i].faultAddr = true, a
			}
		}(i, c[0], c[1])
	}
	wg.Wait()

	var total verifyResult
	for _, r := range results {
		total.bitFlips += r.bitFlips
		total.bytesFlipped += r.bytesFlipped
		if r.firstOffsetValid && (!total.firstOffsetValid || r.firstOffset < total.firstOffset) {
			total.firstOffsetValid = true
			total.firstOffset = r.firstOffset
		}
		if r.faulted && (!total.faulted || r.faultAddr < total.faultAddr) {
			total.faulted, total.faultAddr = true, r.faultAddr
		}
	}
	return total
}

// verifyRange scans buf[lo:hi]. firstOffset is relative to buf, not to lo.
func verifyRange(buf []byte, want byte, lo, hi int) verifyResult {
	var r verifyResult
	record := func(i int, got byte) {
		r.bitFlips += int64(bits.OnesCount8(got ^ want))
		r.bytesFlipped++
		if !r.firstOffsetValid {
			r.firstOffsetValid = true
			r.firstOffset = int64(i)
		}
	}
	wantWord := uint64(want) * 0x0101010101010101
	i := lo
	for ; i+8 <= hi; i += 8 {
		if binary.LittleEndian.Uint64(buf[i:]) == wantWord {
			continue
		}
		for j := i; j < i+8; j++ {
			if buf[j] != want {
				record(j, buf[j])
			}
		}
	}
	for ; i < hi; i++ {
		if buf[i] != want {
			record(i, buf[i])
		}
	}
	return r
}
