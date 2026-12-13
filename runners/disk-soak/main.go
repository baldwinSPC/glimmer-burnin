// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command disk-soak holds a node's storage under sustained, VERIFIED load for
// the whole test window: it writes a file of its own under a declared path,
// fsyncs it, reads it back with the page cache bypassed and checks every block,
// pass after pass, until the window ends.
//
// disk-io measures throughput once and answers "is this drive fast". A drive
// with a controller that throttles once warm, or that returns stale or
// corrupted blocks under sustained traffic, passes that and fails here: the
// slowest complete pass in each direction is the floor it reports, and every
// block read back is compared with what that pass wrote. It is the storage
// member a mixed-load stage runs beside a GPU soak, a CPU soak and a memory
// stress.
//
// A STANDARD LIBRARY runner, for disk-io's licensing reason: fio, IOR and
// elbencho are GPL. It keeps disk-io's safety rules — see soaksafety.go.
//
// Contract:
//
//	exit 0  DISK_SOAK_PASS                 every pass completed and verified
//	exit 1  DISK_SOAK_FAIL: <what>         an I/O error, or a block read back wrong
//	exit 2  DISK_SOAK_SKIP: <reason>       no declared path, or no O_DIRECT here
//	exit 3  DISK_SOAK_ERROR: <what>        machinery, including a refused write
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitSkip  = 2
	exitError = 3
)

func main() { os.Exit(run()) }

// targetFS is the seam for identifying the target's filesystem (fsbacking.go).
var targetFS = identifyFS

func fin(code int, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	switch code {
	case exitSkip:
		fmt.Printf("DISK_SOAK_SKIP: %s\n", sanitize(msg))
	case exitError:
		fmt.Printf("DISK_SOAK_ERROR: %s\n", sanitize(msg))
	case exitFail:
		fmt.Printf("DISK_SOAK_FAIL: %s\n", sanitize(msg))
	}
	logf("%s", msg)
	return code
}

func run() int {
	dir := strings.TrimSpace(os.Getenv("DISK_SOAK_PATH"))
	if dir == "" {
		return fin(exitSkip, "DISK_SOAK_PATH is not set, so there is no declared place to soak. Point it at a "+
			"directory this pod mounts through spec.runner.hostPaths — there is deliberately no default, because "+
			"a default would load the container's own filesystem and call it the node's disk")
	}
	if !directSupported {
		return fin(exitSkip, "this platform has no O_DIRECT, so a soak here would load the page cache "+
			"rather than the device")
	}
	target, err := soakTarget(dir)
	if err != nil {
		return fin(exitError, "%v", err)
	}

	// envInt answers a value that is not a positive whole number with the
	// default (and a log line), so sizeMB and blockKB are positive here.
	sizeMB := envInt("DISK_SOAK_SIZE_MB", 1024)
	blockKB := envInt("DISK_SOAK_BLOCK_KB", 1024)
	duration := envInt("BURNIN_DURATION_SECONDS", 600)
	block := blockKB * 1024
	if block <= 0 || block%alignment != 0 {
		return fin(exitError, "DISK_SOAK_BLOCK_KB=%d is not a positive multiple of the %d-byte alignment "+
			"O_DIRECT requires", blockKB, alignment)
	}
	total := uint64(sizeMB) * 1024 * 1024
	total -= total % uint64(block)
	if total == 0 {
		return fin(exitError, "a %d MiB file holds no whole %d KiB block", sizeMB, blockKB)
	}

	// Before anything else about the target: a directory on tmpfs takes
	// O_DIRECT since Linux 6.6, so the soak would verify RAM and call it a disk.
	id, err := targetFS(dir)
	if err != nil {
		return fin(exitError, "could not identify the filesystem of %s: %v — the write is refused rather than "+
			"soaked on trust that it is a disk", dir, err)
	}
	if err := backingCheck(dir, id); err != nil {
		return fin(exitError, "%v", err)
	}

	free, err := freeBytes(dir)
	if err != nil {
		return fin(exitError, "could not read free space on %s: %v — the write is refused rather than attempted blind", dir, err)
	}
	if err := soakSpaceCheck(free, total); err != nil {
		return fin(exitError, "%v", err)
	}

	metric("diskIoPath", dir)
	logf("disk-soak: %s, %d MiB in %d KiB blocks for %ds, %d bytes free", target, sizeMB, blockKB, duration, free)

	res := soak(target, total, block, time.Now().Add(time.Duration(duration)*time.Second), nil)

	// Cleanup only for a file this run created: a leftover from a crashed run
	// is refused below, and deleting it would destroy what we refused to touch.
	if res.created {
		defer func() {
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				logf("disk-soak: WARNING could not remove %s: %v", target, err)
			}
		}()
	}

	switch {
	case res.exists:
		return fin(exitError, "%s already exists. Refusing to open it: this runner only ever writes a file it "+
			"created. Remove it once you are satisfied it is not something else", target)
	case res.err != nil && (!res.reached || res.openFailed):
		// A soak that never moved a byte has no evidence to report: its
		// ioErrors and diskSoakPasses would be zeros nobody measured.
		if res.reached {
			report(res)
		}
		return fin(exitError, "could not use %s: %v — the soak never reached the device, so this says nothing "+
			"about it", target, res.err)
	case res.err != nil:
		report(res)
		return fin(exitFail, "I/O failed on pass %d: %v", res.passes+1, res.err)
	}
	report(res)
	if res.verifyErrors > 0 {
		return fin(exitFail, "%d block(s) read back did not hold what the pass wrote (first at pass %d, block %d): "+
			"the device returned wrong data and reported success", res.verifyErrors, res.firstBadPass, res.firstBadBlock)
	}
	if res.passes == 0 {
		return fin(exitError, "the window did not fit one complete write-and-verify pass, so no floor was "+
			"measured and the device is unjudged; lower DISK_SOAK_SIZE_MB or lengthen the test")
	}
	fmt.Println("DISK_SOAK_PASS")
	return exitPass
}

// report emits the metrics. The floors are emitted only over complete passes;
// a floor nobody timed is omitted, never printed as zero. The two counts are
// always emitted, since a zero there IS a measurement.
func report(r soakResult) {
	metric("elapsedS", strconv.FormatFloat(r.elapsed.Seconds(), 'f', 1, 64))
	metric("diskSoakPasses", strconv.Itoa(r.passes))
	metric("ioErrors", strconv.Itoa(r.ioErrors))
	metric("diskSoakVerifyErrors", strconv.Itoa(r.verifyErrors))
	if r.writeFloorMBs > 0 {
		metric("diskSoakWriteFloorMBs", strconv.FormatFloat(r.writeFloorMBs, 'f', 3, 64))
	}
	if r.readFloorMBs > 0 {
		metric("diskSoakReadFloorMBs", strconv.FormatFloat(r.readFloorMBs, 'f', 3, 64))
	}
}
