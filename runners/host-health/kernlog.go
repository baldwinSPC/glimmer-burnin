package main

import (
	"bufio"
	"io"
	"os"
	"strings"
)

// Kernel-log probe: the Xid scan.
//
// An Xid is the NVIDIA driver's own fault report, and it is the single most
// informative host-side signal there is — it names double-bit ECC (Xid 48,
// 63, 64), a GPU that fell off the bus (79), MMU faults (13, 31) and thermal
// shutdowns (62). None of it reaches userspace through NVML; it only ever
// appears in the kernel log, which is why this probe exists at all.
//
// Two sources are tried, in order:
//
//   - /dev/kmsg, the kernel's structured log. Preferred: it is the primary,
//     it needs no logging daemon, and it can be differenced exactly, because
//     an open file descriptor keeps its position in the ring buffer.
//   - a plain text kernel log (/var/log/kern.log and friends), differenced by
//     byte offset, for hosts that mount one into the container.
//
// If neither is readable the probe reports xid_source=none and emits NO
// xid_count. That is the fails-closed outcome: a profile thresholding
// xidEvents fails on a node where the Xid scan could not run, rather than
// passing it on a zero nobody measured. See the README for what the pod needs
// in order for /dev/kmsg to be readable at all.

// The patterns themselves live in the shared kernel-log table (kmwPatterns, in
// zz_runnerlib.go), which every load runner reads too, so that two sources of
// one metric cannot disagree about identical hardware. Three counters keep the
// meaning this probe always gave them:
//
//   - xid: the driver's own Xid line, matched loosely ("NVRM: Xid") because the
//     body has changed shape across driver generations and a scan that
//     silently stops matching after an upgrade is worse than one that
//     over-matches.
//   - hw: vendor-neutral hardware-fault markers (MCE, EDAC, amdgpu reset/RAS,
//     AER error reports). Heuristic, so EVIDENCE ONLY and never gated; noisy on
//     firmware-first platforms (a DGX Spark prints "[Hardware Error]:" on every
//     line of every GHES record, corrected ones included, #538).
//   - fatal: lines that state an UNCORRECTED or fatal event by the severity
//     field itself, which is what makes kernelFatalErrors safe to gate.

// kernelLog is a differenceable source of kernel messages.
type kernelLog interface {
	// scan visits every message that appeared since the previous scan, in
	// order. The first call visits everything the source can already see.
	//
	// IT IS A VISITOR AND NOT A []string, AND THAT IS THE WHOLE POINT (#112).
	// Both implementations used to accumulate the entire scan into a slice for
	// a caller that immediately reduced it to two counters, so peak memory was
	// a function of how much log the host had — the kernel ring buffer on the
	// kmsg path, and on the file path the whole unread tail of
	// /var/log/syslog, which is bounded by nothing at all. A Go heap allocation
	// that fails is a runtime fatal error, no deferred recover can intercept
	// it, and the process exits 2: the undeclared skip code, on the one runner
	// in this repository that claims never to skip. Nothing is retained here
	// now, so the scan costs one buffer regardless of the host's uptime.
	scan(visit func(string)) error
	close()
}

type kernelLogProbe struct {
	src    kernelLog
	source string // kmsg | kernlog | none

	pre, win messageCounter
	// baselineOK and windowOK say whether each SAMPLE was actually taken. They
	// are not the same statement as `dropped`, and conflating them is what
	// produced both halves of issue #112's second round: a scan that returned an
	// error yielded (0, 0), which is indistinguishable from a clean scan of a
	// quiet log, and that zero was then published as a measurement.
	baselineOK bool
	windowOK   bool
	dropped    bool
	available  bool
	// tried records every candidate source that did not open, so that
	// xid_source=none can say which and why. See why().
	tried []sourceAttempt
}

// newKernelLogProbe picks a source and, when it cannot, RECORDS WHY.
//
// "xid_source=none" on its own is the same dead end as "runner terminated
// abnormally" was before #52: it says a probe did not run and nothing about what
// to change. Issue #134 is that dead end met on real hardware — /dev/kmsg
// mounted exactly as the CRD documents, and still none, with no way to tell a
// missing mount from a permission problem from a path that was never tried.
//
// So every candidate's failure is kept and reported. The reasons are the ones a
// reader can act on:
//
//	ENOENT  the path is not in the container — the hostPaths mount is missing
//	        or names a different path
//	EACCES  it is there and this process may not read it. On /dev/kmsg there are
//	        TWO independent causes and they are indistinguishable by errno:
//	        kernel.dmesg_restrict=1, which requires CAP_SYSLOG (and a capability
//	        does nothing for a non-root uid, even in a privileged pod); and the
//	        runtime's DEVICE CGROUP, which denies a character device that was
//	        never granted. Satisfying one and not the other still reports none.
//	        On a text kern.log it is the file's own mode — Debian ships
//	        -rw-r----- syslog:adm.
//
// Both are configuration, both are fixable, and neither is visible from
// "xid_source=none".
func newKernelLogProbe(cfg config) *kernelLogProbe {
	p := &kernelLogProbe{source: "none"}

	if cfg.kmsgPath != "" {
		src, err := openKmsg(cfg.kmsgPath)
		if err == nil {
			return &kernelLogProbe{src: src, source: "kmsg", available: true}
		}
		p.tried = append(p.tried, sourceAttempt{path: cfg.kmsgPath, err: err})
	}
	for _, path := range cfg.kernLogPaths {
		src, err := openFileLog(path)
		if err == nil {
			return &kernelLogProbe{src: src, source: "kernlog", available: true}
		}
		p.tried = append(p.tried, sourceAttempt{path: path, err: err})
	}
	return p
}

// sourceAttempt is one candidate that did not work out.
type sourceAttempt struct {
	path string
	err  error
}

// why renders the attempts as one line an operator can act on.
//
// It names the ERRNO rather than the Go error text, because the errno is what
// distinguishes the two configurations that produce this, and it appends the
// remedy for the one that is otherwise invisible.
func (k *kernelLogProbe) why() string {
	if len(k.tried) == 0 {
		return "no kernel-log source was configured (BURNIN_KMSG_PATH and BURNIN_KERN_LOG_PATHS are both empty)"
	}
	parts := make([]string, 0, len(k.tried))
	permission := false
	for _, a := range k.tried {
		w := kmwWhy(a.path, a.err)
		// kmwWhy appends the shared three-part-grant remedy; it is said once
		// below for the whole list instead of once per candidate.
		if base, _, ok := strings.Cut(w, kmwGrantRemedy); ok {
			w, permission = base, true
		}
		parts = append(parts, w)
	}
	out := strings.Join(parts, "; ")
	if permission {
		out += kmwGrantRemedy + ". Alternatively mount a text kernel log this uid can read and point " +
			"BURNIN_KERN_LOG_PATHS at it, though one is usually mode -rw-r----- syslog:adm and unreadable " +
			"for the same reason"
	}
	return out
}

// baseline counts what the log already held before the window opened.
//
// Those Xids are reported separately as xid_preexisting rather than folded into
// xid_count. The distinction is the difference between "this node produced a
// fault while we watched" and "this node produced a fault at some point since
// boot", and only the first is what xidEvents is defined to mean. The second is
// at least as damning for acceptance, which is why it is emitted — a profile
// that wants to hold a node's whole boot against it thresholds xidPreexisting,
// and that choice stays visible in the BurnInTest instead of being hidden here.
func (k *kernelLogProbe) baseline() {
	if !k.available {
		return
	}
	k.pre, k.baselineOK = k.count()
}

// collect closes the window and releases the source.
func (k *kernelLogProbe) collect() {
	if !k.available {
		return
	}
	k.win, k.windowOK = k.count()
	k.src.close()
}

// count drains the source and tallies as it goes, retaining nothing.
//
// The third return is whether the scan COMPLETED, and it is separate from the
// tallies on purpose. A failed scan yields zero messages, which is exactly what
// a clean scan of a quiet log yields, so a caller that reads only the counts
// cannot tell "nothing happened" from "we could not look" — and this runner's
// first rule is that those are different claims.
func (k *kernelLogProbe) count() (messageCounter, bool) {
	var c messageCounter
	if err := k.src.scan(c.visit); err != nil {
		k.dropped = true
		// The partial tally is discarded rather than returned. It is a floor on
		// an interval whose start we do not know, which is not a measurement of
		// anything a threshold could be written against.
		return messageCounter{}, false
	}
	return c, true
}

// emit publishes only the counters that were actually measured.
//
// THE WINDOW COUNT NEEDS BOTH SAMPLES, and that is the part that was wrong. It
// is a difference: the source is positioned by the baseline scan, so the closing
// scan returns what arrived since. If the BASELINE failed, the source was never
// positioned — a file source still sits at byte 0 — so the "window" is the whole
// log, and every Xid the node has ever logged is reported as having happened
// during the burn-in. That is exit 1, a hardware verdict, against healthy
// hardware, on the one phase this operator never retries. If the CLOSING scan
// failed, the window was never read at all, and publishing 0 hands a profile's
// `xidEvents Equal 0` gate a number nobody measured.
//
// So each counter is emitted only when the samples it is made of were taken, and
// omitted otherwise. Omission is the fails-closed outcome this runner already
// documents for an unreadable source, and it is deliberately NOT the `n/a`
// sentinel: `n/a` declares that the HARDWARE cannot produce the value, which is
// a claim about the part, and this is a claim about the probe.
func (k *kernelLogProbe) emit(out *emitter) {
	out.set("xid_source", k.source)
	if !k.available {
		// The whole point of #134: a probe that did not run says what to change.
		out.set("xid_source_detail", k.why())
		return
	}
	if k.baselineOK && k.windowOK {
		out.setInt(keyXidCount, k.win.n("xid"))
		out.setInt("kernel_hw_errors", k.win.n("hw"))
		out.setInt("kernel_fatal_errors", k.win.n("fatal"))
		// The per-class counters of the shared table, windowed like the three
		// above and under the same both-samples rule.
		for _, name := range kmwCounters[3:] {
			out.setInt("kmsg_"+name+"_events", k.win.n(name))
		}
		if len(k.win.t.Events) > 0 {
			out.set("kmsg_event_detail", kmwDescribe(k.win.t.Events, 3))
		}
		if k.win.t.LastXid > 0 {
			out.setInt("last_xid_code", int64(k.win.t.LastXid))
		}
	}
	if k.baselineOK {
		out.setInt("xid_preexisting", k.pre.n("xid"))
		out.setInt("kernel_hw_errors_preexisting", k.pre.n("hw"))
		out.setInt("kernel_fatal_errors_preexisting", k.pre.n("fatal"))
	}
	if k.dropped {
		// The ring buffer wrapped, the reader fell behind, or a scan failed
		// outright. Worth knowing before trusting anything above it — and on the
		// record even when every counter was omitted, because otherwise the only
		// trace of a failed probe is an absence.
		out.setInt("xid_log_dropped", 1)
	}
}

// messageCounter is the entire reason the scan ever produced messages: the
// shared table's tallies. It is a struct with a visit method rather than a closure so the same
// counting rule is reachable from a test without re-stating it.
//
// The tallies are independent, not a partition: a fatal GHES line also carries
// the "[Hardware Error]" prefix and is counted by both hw and fatal.
type messageCounter struct{ t kmwTally }

func (c *messageCounter) visit(m string) { c.t.Add(kmwRecord{Level: -1, Msg: m}) }

// n is one counter from the shared table, by name.
func (c *messageCounter) n(name string) int64 { return c.t.Counts[name] }

// ---------------------------------------------------------------------------
// /dev/kmsg
// ---------------------------------------------------------------------------

// kmsgSource adapts the shared reader (kmwSource, zz_runnerlib.go: raw-fd
// reads, EAGAIN/EPIPE and read-bound handling) to this probe's string visitor.
// host-health differences two full drains, so it opens at the START of the ring
// and counts what was already there as preexisting; a load runner opens at the
// tail instead.
type kmsgSource struct{ *kmwSource }

func openKmsg(path string) (*kmsgSource, error) {
	src, err := kmwOpen(path, false)
	if err != nil {
		return nil, err
	}
	return &kmsgSource{src}, nil
}

func (k *kmsgSource) scan(visit func(string)) error {
	return k.Scan(func(r kmwRecord) { visit(r.Msg) })
}

func (k *kmsgSource) close() { k.Close() }

// ---------------------------------------------------------------------------
// text kernel log
// ---------------------------------------------------------------------------

// fileSource differences a plain text log by byte offset.
type fileSource struct {
	path string
	off  int64
	// info is the file we were reading last time, kept so that a rotation can
	// be told apart from an append.
	info os.FileInfo
}

func openFileLog(path string) (*fileSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return &fileSource{path: path}, nil
}

// scan streams the unread tail of the file.
//
// The tail is bounded by nothing this runner controls — a node that has been up
// for months and never rotated /var/log/syslog presents the whole of it on the
// FIRST scan, which is the baseline taken before any output has been produced.
// Reading it into a slice was the largest unbounded allocation in the runner and
// the most plausible route to the exit 2 of #112.
func (f *fileSource) scan(visit func(string)) error {
	fh, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()

	if st, err := fh.Stat(); err == nil {
		// Two ways the log can move out from under a byte offset, and both must
		// reset it — otherwise the scan seeks past the end of a fresh file and
		// reports a clean window while Xids pile up in it.
		rotated := f.info != nil && !os.SameFile(f.info, st) // renamed away, new file created
		truncated := st.Size() < f.off                       // truncated in place
		if rotated || truncated {
			f.off = 0
		}
		f.info = st
	}
	if _, err := fh.Seek(f.off, io.SeekStart); err != nil {
		return err
	}

	var consumed int64
	r := bufio.NewReader(fh)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			// A trailing partial line is NOT consumed: the writer is mid-line,
			// and the rest of it belongs to the next scan.
			break
		}
		consumed += int64(len(line))
		visit(strings.TrimRight(line, "\n"))
	}
	f.off += consumed
	return nil
}

func (f *fileSource) close() {}
