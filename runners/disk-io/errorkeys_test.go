// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// AN EXIT THAT MEASURED NOTHING EMITS NOTHING MEASURED (#1015).
//
// The reserve refusal returned Error before a byte was written, and the run
// still printed ioErrors=0 beside DISK_IO_ERROR — a zero nobody counted, and
// exactly what a gate of `ioErrors Equal 0` passes on. The drives' before-and-
// after health and the kernel-log window were published the same way, around a
// run that did no I/O.

// measuredKeys are the prefixes of every key that only a run which reached the
// device may print. diskIoPath is configuration and is allowed.
var measuredKeys = []string{
	"writeBandwidthMBs=", "readBandwidthMBs=", "writeSteadyState", "ioLatencyUs=", "p99LatencyUs=",
	"ioErrors=", "randRead", "nvme", "xid_", "kmsg_", "kernel_", "last_xid_code=", "amdgpu_",
}

func assertNothingMeasured(t *testing.T, what, out string) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		for _, k := range measuredKeys {
			if strings.HasPrefix(line, k) {
				t.Errorf("%s printed %q, but the run never reached the device:\n%s", what, line, out)
			}
		}
	}
}

// health is one readable drive, enough for reportNVMe to print.
func health() []driveHealth {
	return []driveHealth{{name: "nvme0", criticalWarning: some(uint8(0)), mediaErrors: some(uint64(0))}}
}

func TestTheReserveRefusalReportsNoMeasuredKeys(t *testing.T) {
	orig := freeSpace
	freeSpace = func(string) (uint64, error) { return 1 << 30, nil } // under the 2 GiB reserve
	t.Cleanup(func() { freeSpace = orig })
	onADisk(t)

	o := measureDir(t.TempDir(), measureConfig(), time.Second)
	if o.code != exitError || !strings.Contains(o.msg, "reserve") {
		t.Fatalf("code %d (%s), want the reserve refusal", o.code, o.msg)
	}
	out := captureStdout(t, func() { report(health(), health(), []outcome{o}) })
	assertNothingMeasured(t, "the reserve refusal", out)

	// The same report for a directory that did reach the device prints both, so
	// the absence above is the gate and not a report that prints nothing.
	ran := outcome{dir: "/a", write: result{bytes: 1 << 20, elapsed: time.Second}, read: result{bytes: 1 << 20, elapsed: time.Second}}
	out = captureStdout(t, func() { report(health(), health(), []outcome{ran}) })
	if !strings.Contains(out, "ioErrors=0\n") || !strings.Contains(out, "nvmeSmartDrives=1\n") {
		t.Errorf("a run that reached the device lost its ioErrors or NVMe health:\n%s", out)
	}
}

func TestALeftoverRefusalPublishesNoKernelLogWindow(t *testing.T) {
	buffered(t)
	fakeFree(t)
	kmsg := filepath.Join(t.TempDir(), "kmsg")
	if err := os.WriteFile(kmsg, []byte("6,1,10,-;boot\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURNIN_KMSG_PATH", kmsg)
	t.Setenv(kmwEnvAfterSeq, "")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, fileName), []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	var o outcome
	out := captureStdout(t, func() { o = measureDir(dir, measureConfig(), time.Second) })
	if o.code != exitError || o.write.bytes != 0 {
		t.Fatalf("code %d bytes %d (%s), want the leftover refusal", o.code, o.write.bytes, o.msg)
	}
	assertNothingMeasured(t, "the leftover refusal", out)

	// A run that wrote publishes its window.
	out = captureStdout(t, func() { o = measureDir(t.TempDir(), measureConfig(), 3*time.Second) })
	if o.code != exitPass || !strings.Contains(out, "xid_source=kmsg\n") {
		t.Errorf("code %d (%s): a run that reached the device did not publish its kernel-log window:\n%s",
			o.code, o.msg, out)
	}
}

func TestIoErrorsIsNotSummedOverADirectoryThatNeverReachedTheDevice(t *testing.T) {
	ran := outcome{dir: "/a", write: result{bytes: 1 << 20, elapsed: time.Second}, read: result{bytes: 1 << 20, elapsed: time.Second}}
	refused := outcome{dir: "/b", code: exitError, msg: "reserve"}

	out := captureStdout(t, func() { reportAll([]outcome{ran, refused}) })
	if strings.Contains(out, "ioErrors=") {
		t.Errorf("ioErrors=0 for a node where /b counted nothing:\n%s", out)
	}

	// Errors a reached directory DID count are a floor, and are kept.
	ran.read.errors = 2
	out = captureStdout(t, func() { reportAll([]outcome{ran, refused}) })
	if !strings.Contains(out, "ioErrors=2\n") {
		t.Errorf("the errors /a counted were dropped:\n%s", out)
	}

	// An open whose first write failed counted an error but measured nothing.
	never := outcome{dir: "/c", code: exitError, write: result{errors: 1}}
	out = captureStdout(t, func() { reportAll([]outcome{never}) })
	if strings.Contains(out, "ioErrors=") {
		t.Errorf("a write that never started reported ioErrors:\n%s", out)
	}
}
