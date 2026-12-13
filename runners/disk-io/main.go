// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command disk-io measures a node's storage: sequential throughput and
// operation latency against a site-declared path, with the page cache bypassed.
//
// Storage is the subsystem this suite otherwise never touches, and on an AI node
// it is not a minor one. Checkpoint writes, dataset streaming and shared-
// filesystem reads are where a training run stalls when the NVMe underneath it
// is degrading, and a drive with a thermal-throttling controller or rising media
// errors passes every other test this operator runs.
//
// It is a STANDARD LIBRARY runner, and that is a licensing decision rather than
// an aesthetic one: fio, IOR and elbencho are all GPL, and a copyleft dependency
// would make this project unpublishable. There is no third-party import here at
// all, and metricnames_test.go asserts it.
//
// Contract:
//
//	exit 0                             the device was measured
//	exit 1                             an I/O error, or a threshold-free failure
//	exit 2  DISK_IO_SKIP: <reason>     does not apply to this node
//	exit 3  DISK_IO_ERROR: <reason>    machinery, including a refused write
//
// What it writes and where is settled in safety.go. Read that before changing
// anything here: this is the one runner in the suite that can destroy the thing
// it is measuring.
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

// fin prints the declared marker for a non-pass outcome.
//
// The marker is required, not decorative: an exit 2 WITHOUT a recognised *_SKIP
// marker is an Error by contract, so a runner that crashes into a 2 cannot be
// mistaken for one that declared itself inapplicable.
func fin(code int, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	switch code {
	case exitSkip:
		fmt.Printf("DISK_IO_SKIP: %s\n", sanitize(msg))
	case exitError:
		fmt.Printf("DISK_IO_ERROR: %s\n", sanitize(msg))
	case exitFail:
		fmt.Printf("DISK_IO_FAIL: %s\n", sanitize(msg))
	}
	logf("%s", msg)
	return code
}

// maxFillPct caps the sustained mode. The reserve is held back as well, so even
// 90 leaves the larger of 10% and 2 GiB of what was free.
const maxFillPct = 90

// sustainedBytes is the write size for DISK_IO_FILL_PCT: pct percent of the free
// space ABOVE the reserve, rounded down to whole blocks. Zero when nothing is
// left above the reserve.
func sustainedBytes(free uint64, pct, block int) uint64 {
	if free <= reserveBytes || pct <= 0 {
		return 0
	}
	n := (free - reserveBytes) * uint64(pct) / 100
	return n / uint64(block) * uint64(block)
}

func isDirectory(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// freeSpace is the seam for the free-space read, which only exists on Linux.
var freeSpace = freeBytes

// targetFS is the seam for identifying a target's filesystem (fsbacking.go),
// which also only exists on Linux.
var targetFS = identifyFS

// config is what every directory is measured with.
type config struct {
	sizeMB, blockKB int
	block           int
	totalBytes      uint64
	depth           int

	// fillPct, when set, sizes the write to that percentage of the free space
	// above the reserve instead of to sizeMB: the sustained mode.
	fillPct int
}

// outcome is one directory's result. It carries what happened rather than
// printing it, so a run over several directories can report the worst of them.
type outcome struct {
	dir     string
	code    int
	msg     string
	write   result
	read    result
	rnd     randResult
	randRan bool
	depth   int

	// The last third of the write, from steadyState; unset when the write was
	// too short to have one.
	steady, steadyCov opt[float64]
}

func (o outcome) stop(code int, format string, args ...any) outcome {
	o.code = code
	o.msg = fmt.Sprintf(format, args...)
	return o
}

// parseDirs splits DISK_IO_PATH into the directories to measure. A comma
// separates them, and the same directory twice is measured once.
func parseDirs(v string) []string {
	var dirs []string
	seen := map[string]bool{}
	for _, d := range strings.Split(v, ",") {
		d = strings.TrimSpace(d)
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	return dirs
}

func run() int {
	dirs := parseDirs(os.Getenv("DISK_IO_PATH"))
	if len(dirs) == 0 && directSupported {
		// Rule 1 is that no directory is ever INVENTED. A directory this
		// container has mounted from a local NVMe namespace is not invented: it
		// is a place the operator already exposed, found rather than guessed,
		// and the container's own overlay filesystem can never match.
		dirs = discoverNVMeDirs("/proc/self/mountinfo", "/sys/block", isDirectory)
		if len(dirs) > 0 {
			logf("disk-io: DISK_IO_PATH is not set; measuring the NVMe-backed mounts found in this pod: %s",
				strings.Join(dirs, ", "))
		}
	}
	if len(dirs) == 0 {
		// Rule 1: no declared path, no test. Inventing one would measure the
		// container's overlay filesystem and report it as the node's NVMe.
		return fin(exitSkip, "DISK_IO_PATH is not set and no read-write NVMe-backed mount was found in this "+
			"pod, so there is no declared place to measure. Point it at a directory this pod mounts through "+
			"spec.runner.hostPaths — there is deliberately no default, because a default would measure the "+
			"container's own filesystem and call it the node's disk")
	}
	if !directSupported {
		return fin(exitSkip, "this platform has no O_DIRECT, so a measurement here would be of the page "+
			"cache rather than the device")
	}

	for _, dir := range dirs {
		if _, err := targetFile(dir); err != nil {
			return fin(exitError, "%v", err)
		}
	}

	cfg := config{
		sizeMB:  envInt("DISK_IO_SIZE_MB", 1024),
		blockKB: envInt("DISK_IO_BLOCK_KB", 1024),
		depth:   envInt("DISK_IO_RANDREAD_DEPTH", defaultRandDepth),
		fillPct: envInt("DISK_IO_FILL_PCT", 0),
	}
	if cfg.fillPct > maxFillPct {
		return fin(exitError, "DISK_IO_FILL_PCT=%d is above %d. The write is sized from the free space above "+
			"the %s reserve, and a burn-in must not be the reason a node starts evicting for disk pressure",
			cfg.fillPct, maxFillPct, humanBytes(reserveBytes))
	}
	duration := envInt("BURNIN_DURATION_SECONDS", 120)

	cfg.block = cfg.blockKB * 1024
	if cfg.block%alignment != 0 {
		return fin(exitError, "DISK_IO_BLOCK_KB=%d gives a %d-byte block, which is not a multiple of the "+
			"%d-byte alignment O_DIRECT requires", cfg.blockKB, cfg.block, alignment)
	}
	cfg.totalBytes = uint64(cfg.sizeMB) * 1024 * 1024

	// The drives' own account of themselves, before and after. Read here and not
	// earlier so a run that skips or refuses its configuration touches nothing.
	before := readNVMeHealth(nvmeSysRoot, nvmeDevRoot, readSmartLog)

	// Every directory gets an equal share of the window, so a node with several
	// drives is held for the duration it was given and not for a multiple of it.
	share := time.Duration(duration) * time.Second / time.Duration(len(dirs))
	outs := make([]outcome, 0, len(dirs))
	for _, dir := range dirs {
		outs = append(outs, measureDir(dir, cfg, share))
	}

	after := readNVMeHealth(nvmeSysRoot, nvmeDevRoot, readSmartLog)
	report(before, after, outs)
	return finish(outs)
}

// reached reports whether a directory's run got as far as moving data to the
// device. Every exit before that — no free-space reading, the reserve refusal,
// a leftover file, an open that failed — measured nothing, and its counters are
// zeros nobody took (#1015).
func (o outcome) reached() bool { return o.write.bytes > 0 }

// report emits the run's metrics. The drives' health is a before-and-after
// reading around THIS run's I/O, so a run in which no directory reached the
// device has nothing to attribute to it and reports none of it.
func report(before, after []driveHealth, outs []outcome) {
	for _, o := range outs {
		if o.reached() {
			reportNVMe(before, after)
			break
		}
	}
	reportAll(outs)
}

// finish prints the one marker for the run and returns its exit code. The worst
// outcome decides: a failed drive is not excused by a healthy neighbour, and a
// directory that could not be measured leaves the node unjudged even if the
// others passed.
func finish(outs []outcome) int {
	rank := func(code int) int {
		switch code {
		case exitFail:
			return 3
		case exitError:
			return 2
		case exitSkip:
			return 1
		}
		return 0
	}
	worst := exitPass
	for _, o := range outs {
		if rank(o.code) > rank(worst) {
			worst = o.code
		}
	}
	if worst == exitPass {
		for _, o := range outs {
			logf("disk-io: %s: write %.1f MB/s, read %.1f MB/s", o.dir,
				throughputMBs(o.write.bytes, o.write.elapsed), throughputMBs(o.read.bytes, o.read.elapsed))
		}
		return exitPass
	}
	var msgs []string
	for _, o := range outs {
		if o.code == worst {
			if len(outs) > 1 {
				msgs = append(msgs, o.dir+": "+o.msg)
			} else {
				msgs = append(msgs, o.msg)
			}
		}
	}
	return fin(worst, "%s", strings.Join(msgs, "; "))
}

// measureDir runs the write, the read-back and the random-read pass against one
// directory.
func measureDir(dir string, cfg config, window time.Duration) outcome {
	o := outcome{dir: dir, depth: cfg.depth}
	target, err := targetFile(dir)
	if err != nil {
		return o.stop(exitError, "%v", err)
	}

	// Before anything else about the target: a directory on tmpfs takes
	// O_DIRECT since Linux 6.6, so nothing later would tell it from a disk.
	id, err := targetFS(dir)
	if err != nil {
		return o.stop(exitError, "could not identify the filesystem of %s: %v — the write is refused rather "+
			"than measured on trust that it is a disk", dir, err)
	}
	if err := backingCheck(dir, id); err != nil {
		return o.stop(exitError, "%v", err)
	}

	free, err := freeSpace(dir)
	if err != nil {
		return o.stop(exitError, "could not read free space on %s: %v — the write is refused rather than "+
			"attempted blind", dir, err)
	}
	if cfg.fillPct > 0 {
		cfg.totalBytes = sustainedBytes(free, cfg.fillPct, cfg.block)
		if cfg.totalBytes == 0 {
			return o.stop(exitError, "%s has %s free, which leaves nothing above the %s reserve to write "+
				"in sustained mode", dir, humanBytes(free), humanBytes(reserveBytes))
		}
		cfg.sizeMB = int(cfg.totalBytes >> 20)
	}
	if err := spaceCheck(free, cfg.totalBytes); err != nil {
		return o.stop(exitError, "%v", err)
	}

	logf("disk-io: %s, %d MiB in %d KiB blocks, %s free", target, cfg.sizeMB, cfg.blockKB, humanBytes(free))

	// The kernel-log watch spans the whole load (write, read, random read) and
	// is published on every exit below, so an NVMe timeout or controller reset
	// during THIS test's window is attributed to it and nothing earlier is. The
	// reader and signature table are the shared ones in zz_kernsig.go.
	//
	// It is published only once the write has reached the device: the refusals
	// and open failures below the watch measured nothing, and a zero count of a
	// window in which no I/O ran is not a measurement (#1015).
	reached := false
	defer watchKernelLog(func(key, value string) {
		if reached {
			metric(key, value)
		}
	})()

	writeDeadline, deadline := passDeadlines(time.Now(), window)

	write, werr := writePass(target, cfg.totalBytes, cfg.block, writeDeadline)
	o.write = write
	reached = o.reached()

	// CLEANUP IS ARMED ONLY FOR A FILE THIS RUN CREATED, and that is why it is
	// registered HERE rather than before the write.
	//
	// It used to be armed before writePass, with the reasoning that a burn-in
	// leaving a gigabyte behind on each of a thousand nodes has done damage of
	// its own kind. True, and still handled — but it also fired on the ONE path
	// where the file is not ours: the O_EXCL refusal below. So the runner
	// declined to open a leftover from a crashed run, told the operator it had
	// been left alone and to inspect it, and then deleted it. That is worse than
	// having no check at all: without it the data is overwritten and the
	// operator knows the runner touched it; with it, the data is gone and the
	// operator has been told it is safe. Observed on a real ext4 volume (#242).
	//
	// An open that failed for any other reason created nothing, so removing is a
	// no-op there and the ordering costs nothing.
	if !isExistErr(werr) {
		defer func() {
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				logf("disk-io: WARNING could not remove %s: %v", target, err)
			}
		}()
	}

	if werr != nil {
		if isExistErr(werr) {
			return o.stop(exitError, "%s already exists. Refusing to open it: this runner only ever writes a "+
				"file it created, so a leftover from a crashed run is a refusal rather than an overwrite. "+
				"Remove it once you are satisfied it is not something else", target)
		}
		// A FAILURE TO OPEN IS NOT A FAILING DISK. Exit 1 is a hardware verdict
		// and is never retried, so it belongs only to something the run actually
		// measured about the device. A read-only mount, a directory the runner's
		// uid cannot write, a hostPath that resolves to a file — every one of
		// those stopped the measurement from happening and is exit 3.
		//
		// This shipped reporting `permission denied` as a FAILED disk, which
		// would have condemned every node sharing one bad mount with the retry
		// budget unspent — the compute-smoke v0.1.0 mistake in a new runner.
		if write.bytes == 0 {
			return o.stop(exitError, "could not write to %s: %v — the measurement never started, so this "+
				"says nothing about the device", target, werr)
		}
		// Past the first byte the device was reached and it failed, which IS a
		// verdict about the part.
		return o.stop(exitFail, "write failed after %s: %v", humanBytes(write.bytes), werr)
	}

	if len(write.lat) > 1 {
		// The last latency is the flush, which is not a block.
		if m, c, ok := steadyState(write.lat[:len(write.lat)-1], cfg.block); ok {
			o.steady, o.steadyCov = some(m), some(c)
		}
	}

	read, rerr := readPass(target, cfg.block, splitReadWindow(time.Now(), deadline))
	o.read = read
	if rerr != nil {
		// The same asymmetry the write path above already observes, and for the
		// same reason. A read that never reached the device — the file could
		// not be opened, O_DIRECT was refused, the mount went away — measured
		// nothing, so it cannot be a verdict about the part.
		if read.bytes == 0 {
			return o.stop(exitError, "could not read back from %s: %v — the read never reached the device, "+
				"so this says nothing about it", target, rerr)
		}
		// Past the first byte the device was reached and it failed, which IS a
		// verdict about the part.
		return o.stop(exitFail, "read failed after %s: %v", humanBytes(read.bytes), rerr)
	}

	// THE DEVICE RETURNED DIFFERENT DATA THAN WAS WRITTEN. The read reached the
	// device and got an answer that is wrong, which is as much a verdict about
	// the part as an I/O error and is never a configuration fault.
	if read.corrupt > 0 {
		return o.stop(exitFail, "read-back verification failed: %d block(s) differ from what was written, "+
			"the first at file offset %d, so the data did not survive the storage path",
			read.corrupt, read.firstCorrupt)
	}

	// The random-read pass (#545) gets whatever the sequential read left. It
	// runs only over what this run itself wrote, so rule 4 holds: no site data
	// is ever read.
	if write.bytes > 0 && read.bytes > 0 {
		rnd, rndErr := randReadPass(target, write.bytes, cfg.depth, deadline)
		o.rnd, o.randRan = rnd, true
		if rndErr != nil {
			if !rnd.reached {
				return o.stop(exitError, "the random-read pass never reached the device (%v), so it says "+
					"nothing about it", rndErr)
			}
			return o.stop(exitFail, "random read failed after %d reads: %v", rnd.ops, rndErr)
		}
	}

	// NEITHER DIRECTION MOVING DATA IS AN ERROR, NOT A FAIL, and the two are
	// reported apart because "the run completed without moving data (wrote
	// 1073741824, read 0 bytes)" contradicted itself in the one message an
	// operator had to work from.
	//
	// Exit 1 is a permanent hardware verdict that is never retried. It belongs
	// only to something the run actually measured about the device, and a pass
	// that moved no bytes measured nothing — this is the compute-smoke v0.1.0
	// mistake, which this file already cites by name a few lines above.
	if write.bytes == 0 {
		return o.stop(exitError, "the write pass moved no data, so nothing was measured and the device is "+
			"unjudged. Check the size and duration this test was given")
	}
	if read.bytes == 0 {
		return o.stop(exitError, "the write moved %s but the read moved nothing, so no read was measured "+
			"and readBandwidthMBs is absent. The device is unjudged rather than failing",
			humanBytes(write.bytes))
	}
	return o
}

// worst folds one value per directory into one for the node. It reports ok only
// when EVERY directory has a value: a figure for the node taken from the
// directories that happened to produce one would let a drive that measured
// nothing hide behind its neighbour. higher says which direction is worse.
func worst(vals []opt[float64], higher bool) (float64, bool) {
	if len(vals) == 0 {
		return 0, false
	}
	w := vals[0].v
	for _, v := range vals {
		if !v.ok {
			return 0, false
		}
		if (higher && v.v > w) || (!higher && v.v < w) {
			w = v.v
		}
	}
	return w, true
}

// reportAll emits the metrics.
//
// A direction that moved no bytes emits NOTHING for itself rather than a zero.
// A zero MB/s is a measurement nobody took, and a floor gate on it would fail a
// node for a run that never started — the same rule host-health follows when it
// cannot read /dev/kmsg.
//
// With several directories each metric is the WORST across them (slowest,
// highest latency, errors summed), and is omitted unless every directory
// produced it. A single directory reports exactly its own figures.
func reportAll(outs []outcome) {
	var dirs []string
	var wbw, rbw, lat, p99, iops, rp99, steady, cov []opt[float64]
	errs, ran, depth, allReached := 0, false, 0, true
	for _, o := range outs {
		dirs = append(dirs, o.dir)
		if o.reached() {
			errs += o.write.errors + o.read.errors + o.rnd.errors
		} else {
			allReached = false
		}

		var w, r opt[float64]
		if o.write.bytes > 0 && o.write.elapsed > 0 {
			w = some(throughputMBs(o.write.bytes, o.write.elapsed))
		}
		if o.read.bytes > 0 && o.read.elapsed > 0 {
			r = some(throughputMBs(o.read.bytes, o.read.elapsed))
		}
		wbw, rbw = append(wbw, w), append(rbw, r)
		steady, cov = append(steady, o.steady), append(cov, o.steadyCov)

		// Latency is reported over BOTH directions together, because the metric
		// registry has one ioLatencyUs and a drive that stalls does not care
		// which way the traffic was going.
		all := append(append(latencies{}, o.write.lat...), o.read.lat...)
		var m, p opt[float64]
		if len(all) > 0 {
			m, p = some(all.micros(all.mean())), some(all.micros(all.percentile(99)))
		}
		lat, p99 = append(lat, m), append(p99, p)

		var i, rp opt[float64]
		if o.randRan {
			ran, depth = true, o.depth
			if o.rnd.ops > 0 && o.rnd.elapsed > 0 {
				i = some(o.rnd.iops())
				if v, ok := o.rnd.p99Us(); ok {
					rp = some(v)
				}
			}
		}
		iops, rp99 = append(iops, i), append(rp99, rp)
	}

	metric("diskIoPath", strings.Join(dirs, ","))
	if v, ok := worst(wbw, false); ok {
		metric("writeBandwidthMBs", trim(v))
	}
	if v, ok := worst(rbw, false); ok {
		metric("readBandwidthMBs", trim(v))
	}
	if v, ok := worst(steady, false); ok {
		metric("writeSteadyStateMBs", trim(v))
	}
	if v, ok := worst(cov, true); ok {
		metric("writeSteadyStateCov", trim(v))
	}
	if v, ok := worst(lat, true); ok {
		metric("ioLatencyUs", trim(v))
	}
	if v, ok := worst(p99, true); ok {
		metric("p99LatencyUs", trim(v))
	}
	if ran {
		metric("randReadQueueDepth", strconv.Itoa(depth))
	}
	// Only a directory that ran the pass can be asked for its figure; one that
	// never reached it already failed or errored, and is in the exit code.
	if v, ok := worst(onlyRan(outs, iops), false); ok {
		metric("randReadIops", strconv.FormatFloat(v, 'f', 0, 64))
	}
	if v, ok := worst(onlyRan(outs, rp99), true); ok {
		metric("randReadP99LatencyUs", trim(v))
	}

	// Emitted including zero once every directory reached the device. Unlike
	// bandwidth, a zero here IS a measurement: the run reached the device and
	// counted no errors, which is exactly what a gate of `ioErrors Equal 0` needs
	// to see to pass a healthy node. It is the sum over EVERY pass of every
	// directory, the random-read pass included: it used to be printed once,
	// before that pass, so a run that failed there left ioErrors=0 beside exit 1.
	//
	// A directory that never reached the device counted nothing, so its zero is
	// not a measurement: with one in the run the sum is reported only when it is
	// already above zero, a floor that is real however the rest would have gone.
	// A run where none reached it — the reserve refusal is the common case —
	// prints no ioErrors at all (#1015).
	if allReached || errs > 0 {
		metric("ioErrors", strconv.Itoa(errs))
	}
}

// onlyRan keeps the per-directory values of the directories that reached the
// random-read pass.
func onlyRan(outs []outcome, vals []opt[float64]) []opt[float64] {
	var kept []opt[float64]
	for i, o := range outs {
		if o.randRan {
			kept = append(kept, vals[i])
		}
	}
	return kept
}

// reportNVMe emits the drives' health. Nothing is emitted for a node with no
// NVMe controller, and nothing for a field that could not be read.
func reportNVMe(before, after []driveHealth) {
	for _, d := range after {
		if d.smartErr != nil {
			logf("disk-io: %s: SMART log not read, its fields are not reported: %v", d.name, d.smartErr)
		}
	}
	for _, m := range nvmeMetrics(before, after) {
		metric(m.key, m.value)
	}
}

// isExistErr reports whether an open failed because the file was already there.
//
// Checked in two ways because the runner's own openFile seam may wrap it: the
// distinction between "this file is not mine" and every other open failure
// decides both the exit code and whether cleanup is armed, so it must not
// depend on which layer produced the error.
func isExistErr(err error) bool {
	return err != nil && (os.IsExist(err) || strings.Contains(err.Error(), "file exists"))
}

func trim(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }

// watchKernelLog opens the shared kernel-log watch at the tail of
// BURNIN_KMSG_PATH (default /dev/kmsg) and returns the function that drains it
// and publishes the window's counters through set. When the log cannot be read
// the counters are absent and xid_source says why, which fails a gate on them
// closed.
func watchKernelLog(set func(key, value string)) func() {
	path := envOr("BURNIN_KMSG_PATH", "/dev/kmsg")
	w, openErr := kmwStart(path, kmwOptionsFromEnv())
	return func() {
		var drainErr error
		if w != nil {
			drainErr = w.Drain()
			defer w.Close()
		}
		kmwEmit(set, path, w, openErr, drainErr)
	}
}
