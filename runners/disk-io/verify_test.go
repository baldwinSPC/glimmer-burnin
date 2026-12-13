// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// writeFile writes 4 MiB in 1 MiB blocks and returns its path.
func writeVerified(t *testing.T) string {
	t.Helper()
	buffered(t)
	path := filepath.Join(t.TempDir(), fileName)
	if _, err := writePass(path, 4<<20, 1<<20, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	return path
}

func flipByte(t *testing.T, path string, off int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, off); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x40
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
}

func TestTheReadBackAcceptsWhatWasWritten(t *testing.T) {
	path := writeVerified(t)
	res, err := readPass(path, 1<<20, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if res.corrupt != 0 || res.errors != 0 || res.firstCorrupt != -1 {
		t.Errorf("a clean file read back as corrupt=%d errors=%d first=%d", res.corrupt, res.errors, res.firstCorrupt)
	}
}

// The case the read pass could not see before: the right number of bytes, one
// of them wrong.
func TestTheReadBackCatchesASingleFlippedByte(t *testing.T) {
	path := writeVerified(t)
	const off = 2<<20 + 12345
	flipByte(t, path, off)

	res, err := readPass(path, 1<<20, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("corruption is a finding, not an I/O error: %v", err)
	}
	if res.bytes != 4<<20 {
		t.Errorf("read %d bytes: the pass should read on past a bad block and count them all", res.bytes)
	}
	if res.corrupt != 1 || res.errors != 1 {
		t.Errorf("corrupt=%d errors=%d, want 1 and 1", res.corrupt, res.errors)
	}
	if res.firstCorrupt != off {
		t.Errorf("first corrupt offset %d, want %d", res.firstCorrupt, off)
	}
}

// A block returned from the wrong place has valid-looking data, which only the
// per-block stamp distinguishes.
func TestTheReadBackCatchesBlocksSwappedInPlace(t *testing.T) {
	path := writeVerified(t)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const mb = 1 << 20
	swapped := append(append(append([]byte{}, body[mb:2*mb]...), body[:mb]...), body[2*mb:]...)
	if err := os.WriteFile(path, swapped, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := readPass(path, mb, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if res.corrupt != 2 {
		t.Errorf("corrupt blocks = %d, want the 2 swapped ones", res.corrupt)
	}
}

func TestDataFromAnEarlierRunDoesNotVerifyAgainstThisOne(t *testing.T) {
	path := writeVerified(t)
	old := runSeed
	runSeed = old + 1
	t.Cleanup(func() { runSeed = old })
	res, err := readPass(path, 1<<20, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if res.corrupt != 4 {
		t.Errorf("corrupt blocks = %d, want all 4", res.corrupt)
	}
}

func TestEveryBlockIsDistinct(t *testing.T) {
	path := writeVerified(t)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const mb = 1 << 20
	for i := 1; i < 4; i++ {
		if bytes.Equal(body[:mb], body[i*mb:(i+1)*mb]) {
			t.Errorf("block %d equals block 0", i)
		}
	}
}

// With several directories the run reports the worst of them, and a corrupt
// one makes the run a Fail whatever its neighbours did.
func measureConfig() config {
	return config{sizeMB: 4, blockKB: 1024, block: 1 << 20, totalBytes: 4 << 20, depth: 4}
}

func fakeFree(t *testing.T) {
	t.Helper()
	orig := freeSpace
	freeSpace = func(string) (uint64, error) { return 1 << 40, nil }
	t.Cleanup(func() { freeSpace = orig })
	onADisk(t)
}

func TestMeasureDirPassesACleanDirectoryAndLeavesNothingBehind(t *testing.T) {
	buffered(t)
	fakeFree(t)
	dir := t.TempDir()
	o := measureDir(dir, measureConfig(), 3*time.Second)
	if o.code != exitPass {
		t.Fatalf("code %d: %s", o.code, o.msg)
	}
	if !o.randRan || o.write.bytes == 0 || o.read.bytes == 0 {
		t.Errorf("a pass was skipped: %+v", o)
	}
	if _, err := os.Stat(filepath.Join(dir, fileName)); !os.IsNotExist(err) {
		t.Errorf("the test file was left behind: %v", err)
	}
}

func TestACorruptReadBackIsAHardwareVerdict(t *testing.T) {
	buffered(t)
	fakeFree(t)
	dir := t.TempDir()

	// Corrupt the file between the write and the read by wrapping the open for
	// reading: the first read-only open flips a byte first.
	orig := openFile
	flipped := false
	openFile = func(path string, flags int, perm os.FileMode) (*os.File, error) {
		if flags&(os.O_WRONLY|os.O_RDWR) == 0 && !flipped {
			flipped = true
			flipByte(t, path, 100)
		}
		return orig(path, flags, perm)
	}
	t.Cleanup(func() { openFile = orig })

	o := measureDir(dir, measureConfig(), 3*time.Second)
	if o.code != exitFail {
		t.Fatalf("code %d (%s), want Fail: the device returned the wrong data", o.code, o.msg)
	}
	if !strings.Contains(o.msg, "read-back verification failed") {
		t.Errorf("message %q does not say what failed", o.msg)
	}
	if o.read.errors != 1 {
		t.Errorf("read errors = %d, want the corrupt block counted", o.read.errors)
	}
}

func TestIoErrorsIncludesRandomReadErrorsAndIsEmittedOnce(t *testing.T) {
	out := captureStdout(t, func() {
		reportAll([]outcome{{
			dir:     "/mnt/a",
			write:   result{bytes: 1 << 20, elapsed: time.Second, lat: latencies{time.Millisecond}},
			read:    result{bytes: 1 << 20, elapsed: time.Second, lat: latencies{time.Millisecond}, errors: 1},
			rnd:     randResult{errors: 2, reached: true, ops: 5, elapsed: time.Second, hist: newLatHist()},
			randRan: true, depth: 8,
		}})
	})
	if n := strings.Count(out, "ioErrors="); n != 1 {
		t.Errorf("ioErrors printed %d times:\n%s", n, out)
	}
	if !strings.Contains(out, "ioErrors=3\n") {
		t.Errorf("ioErrors should be 1 read + 2 random-read errors:\n%s", out)
	}
}

func TestAFailureInTheRandomPassStillReportsItsErrors(t *testing.T) {
	buffered(t)
	fakeFree(t)
	// The second read-only open is the first random-read worker. Shortly after
	// it starts, the file is truncated under the pass: reads that had worked
	// then come back short, so the device was reached and then failed.
	orig := openFile
	var reads atomic.Int32
	openFile = func(path string, flags int, perm os.FileMode) (*os.File, error) {
		if flags&(os.O_WRONLY|os.O_RDWR) == 0 {
			if reads.Add(1) == 2 {
				go func() {
					time.Sleep(150 * time.Millisecond)
					_ = os.Truncate(path, 0)
				}()
			}
		}
		return orig(path, flags, perm)
	}
	t.Cleanup(func() { openFile = orig })

	o := measureDir(t.TempDir(), measureConfig(), 3*time.Second)
	if o.code != exitFail || o.rnd.errors == 0 {
		t.Fatalf("code %d errors %d (%s): want a Fail with the random-read errors counted", o.code, o.rnd.errors, o.msg)
	}
	out := captureStdout(t, func() { reportAll([]outcome{o}) })
	want := "ioErrors=" + strconv.Itoa(o.write.errors+o.read.errors+o.rnd.errors) + "\n"
	if !strings.Contains(out, want) || strings.Contains(out, "ioErrors=0") {
		t.Errorf("want %q in:\n%s", want, out)
	}
}

func TestSeveralDirectoriesReportTheWorstAndOmitWhatAnyOfThemLacks(t *testing.T) {
	fast := outcome{dir: "/a", write: result{bytes: 2e6, elapsed: time.Second}, read: result{bytes: 4e6, elapsed: time.Second}}
	slow := outcome{dir: "/b", write: result{bytes: 1e6, elapsed: time.Second}, read: result{bytes: 1e6, elapsed: time.Second}}
	out := captureStdout(t, func() { reportAll([]outcome{fast, slow}) })
	if !strings.Contains(out, "writeBandwidthMBs=1.000\n") || !strings.Contains(out, "readBandwidthMBs=1.000\n") {
		t.Errorf("not the slowest drive's figures:\n%s", out)
	}
	if !strings.Contains(out, "diskIoPath=/a,/b\n") {
		t.Errorf("paths missing:\n%s", out)
	}

	// The second directory measured nothing: the node has no write figure, not
	// the first drive's.
	none := outcome{dir: "/b", code: exitError}
	out = captureStdout(t, func() { reportAll([]outcome{fast, none}) })
	if strings.Contains(out, "writeBandwidthMBs") || strings.Contains(out, "readBandwidthMBs") {
		t.Errorf("a figure was reported for a node where one drive measured nothing:\n%s", out)
	}
}

func TestFinishTakesTheWorstOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		outs []outcome
		want int
	}{
		{"all pass", []outcome{{}, {}}, exitPass},
		{"error beats pass", []outcome{{}, {code: exitError, msg: "x"}}, exitError},
		{"fail beats error", []outcome{{code: exitError, msg: "x"}, {code: exitFail, msg: "y"}}, exitFail},
	} {
		if got := captureCode(t, func() int { return finish(tc.outs) }); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestParseDirs(t *testing.T) {
	got := parseDirs(" /a, /b ,/a,,")
	if strings.Join(got, "|") != "/a|/b" {
		t.Errorf("got %q", got)
	}
	if len(parseDirs("  ")) != 0 {
		t.Error("blank produced a directory")
	}
}

func captureCode(t *testing.T, f func() int) int {
	t.Helper()
	var code int
	captureStdout(t, func() { code = f() })
	return code
}

// captureStdout returns what f printed on stdout.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r)
		done <- b.String()
	}()
	func() {
		defer func() { os.Stdout = orig; _ = w.Close() }()
		f()
	}()
	return <-done
}
