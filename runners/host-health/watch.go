package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Run-scoped watch mode (#717).
//
// The ordinary host-health run samples twice, 15 to 30 seconds apart, while the
// node is idle — so an Xid, an AER storm or a link flap during a LATER test is
// only ever seen as *_preexisting evidence on the next run, and nothing gates on
// that. With BURNIN_FAULT_WATCH=1 the same probes run for the whole of a
// BurnInRun instead: the operator starts one of these per node beside the
// tests, reads it when the run ends, and attributes every fault to the test that
// was running at the moment it happened.
//
// It is this runner, not a new one, on purpose. Every counter it reports, the
// rules for when a counter is omitted rather than zeroed, and the gate it
// applies are exactly host-health's, so a profile thresholds `xidEvents Equal 0`
// on the watch in the words it already uses for the 15-second sample, and the
// two can never disagree about what a counter means.
//
// What differs is only the window and how the report reaches the operator. A
// watcher is read while it is still RUNNING — reading it is what ends its
// window — and its log over a multi-day run is far longer than the tail the
// operator fetches. So it prints self-contained blocks (pkg/runner's
// FaultWatchBlockMarker): a whole block whenever anything in it changed, and a
// one-line heartbeat otherwise — but never more than maxHeartbeatsPerBlock
// heartbeats in a row, so the last block stays inside that tail. The protocol
// and its three rules are documented once, in pkg/runner/faultwatch.go.

// Watch-mode environment. BURNIN_FAULT_WATCH is what the operator sets; the
// rest have defaults that are right for a pod.
const (
	envFaultWatch         = "BURNIN_FAULT_WATCH"
	envFaultWatchSince    = "BURNIN_FAULT_WATCH_SINCE"
	envFaultWatchInterval = "BURNIN_FAULT_WATCH_INTERVAL_SECONDS"
)

// Protocol strings. They are pkg/runner's constants, restated because this
// runner's non-test sources are standard-library only; watch_test.go asserts
// they agree.
const (
	faultWatchBlockMarker    = "BURNIN_FAULT_WATCH_BLOCK"
	faultWatchEventsArtifact = "fault-events.ndjson"
	keyWatchStarted          = "fault_watch_started_unix"
	keyWatchThrough          = "fault_watch_through_unix"
	keyWatchSince            = "fault_watch_since_unix"
	keyWatchExit             = "fault_watch_exit"
)

const (
	// defaultWatchInterval is how often the counters are re-read and a block
	// is reconsidered. It bounds how stale the operator's final read can be,
	// and the operator waits out up to a few of these after the last test
	// before it closes the watch.
	defaultWatchInterval = 15 * time.Second
	// maxHeartbeatsPerBlock is how many heartbeats may follow a block before
	// the block is printed again unchanged. The operator reads only the last
	// 2000 lines of this log, and a block that scrolled out of that window
	// leaves only heartbeats, which ARE no report: a clean node, where nothing
	// changes, would then be recorded as unwatched after about 8 hours. 240
	// heartbeats is an hour at the default interval; with the largest block
	// (the metric set plus maxWatchEvents events, a few hundred lines) the last
	// block always sits well inside the window.
	maxHeartbeatsPerBlock = 240
	// watchDrainEvery is how often the kernel log is drained. Cheap, and it
	// is what keeps an event's read-time close to its real time on a source
	// whose records carry no timestamp of their own.
	watchDrainEvery = 2 * time.Second
	// maxWatchEvents bounds the event list a block carries. A block has to
	// fit in the tail the operator fetches (2000 lines, 1 MiB) with room to
	// spare; counts continue past it and the overflow is reported.
	maxWatchEvents = 200
	// maxEventDetail bounds one event's text for the same reason.
	maxEventDetail = 400
)

// faultEvent mirrors pkg/runner.FaultEvent field for field.
type faultEvent struct {
	Time     time.Time `json:"time"`
	Source   string    `json:"source"`
	Seq      uint64    `json:"seq,omitempty"`
	Severity string    `json:"severity"`
	Classes  []string  `json:"classes,omitempty"`
	Device   string    `json:"device,omitempty"`
	Code     int       `json:"code,omitempty"`
	Detail   string    `json:"detail"`
}

// watchConfig is the part of the environment only watch mode reads.
type watchConfig struct {
	enabled  bool
	since    time.Time // zero: no lower bound was asked for
	interval time.Duration
	procRoot string
}

func watchConfigFromEnv() watchConfig {
	wc := watchConfig{
		enabled:  strings.TrimSpace(os.Getenv(envFaultWatch)) == "1",
		interval: defaultWatchInterval,
		procRoot: envOr("BURNIN_PROC_ROOT", "/proc"),
	}
	if v := strings.TrimSpace(os.Getenv(envFaultWatchSince)); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			wc.since = t
		}
	}
	if n := envInt(envFaultWatchInterval, 0); n > 0 {
		wc.interval = time.Duration(n) * time.Second
	}
	return wc
}

// bootTime maps the kernel's clock onto the wall clock: now minus uptime.
//
// /dev/kmsg stamps each record with the kernel's monotonic clock, and
// /proc/uptime is the boot-time clock. They differ only by time spent
// suspended, which an accelerator node under burn-in does not do. The
// resolution is /proc/uptime's, 10 ms, far finer than the one-second
// timestamps the attempts this is compared against carry.
func bootTime(procRoot string, now time.Time) (time.Time, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, "uptime"))
	if err != nil {
		return time.Time{}, false
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return time.Time{}, false
	}
	up, err := strconv.ParseFloat(f[0], 64)
	if err != nil || up <= 0 {
		return time.Time{}, false
	}
	return now.Add(-time.Duration(up * float64(time.Second))), true
}

// watcher is the state of one run-scoped watch.
type watcher struct {
	cfg  config
	wc   watchConfig
	klog *kernelLogProbe

	boot   time.Time
	bootOK bool

	started time.Time

	gpu0  gpuSample
	aer0  aerSample
	nic0  nicSample
	amd0  amdSample
	edac0 edacSample

	// prev is the last reading of each counter an event can be derived from,
	// and prevAt when it was taken.
	prev     map[string]int64
	prevAt   time.Time
	prevEDAC edacSample

	events        []faultEvent
	eventsDropped int64
	// changed is set whenever something a block would carry has moved since
	// the last block was printed.
	changed   bool
	lastBlock string
	// heartbeats counts the heartbeats printed since the last block.
	heartbeats int
}

// scanRecords visits records from either source. /dev/kmsg yields stamped
// records; a text log yields lines with no stamp, which is what the event's
// Source says.
func (k *kernelLogProbe) scanRecords(visit func(kmwRecord)) error {
	if ks, ok := k.src.(*kmsgSource); ok {
		return ks.Scan(visit)
	}
	if as, ok := k.src.(*agentSource); ok {
		return as.ScanRecords(visit)
	}
	return k.src.scan(func(m string) { visit(kmwRecord{Level: -1, Msg: m}) })
}

// watch runs until stop reports true and returns the exit code.
func watch(cfg config, wc watchConfig, w io.Writer, stop func() bool) (code int) {
	wt := &watcher{cfg: cfg, wc: wc, started: cfg.now()}
	wt.boot, wt.bootOK = bootTime(wc.procRoot, wt.started)

	defer func() {
		v := recover()
		if v == nil {
			return
		}
		code = exitError
		// No block follows, so the operator reads the LAST block and a pod
		// that has terminated; it records the watch as broken, not clean.
		fmt.Fprintf(w, "HOST_HEALTH_ERROR: the fault watcher panicked (%s) — the rest of this run on this node is UNWATCHED\n",
			sanitize(panicSummary(v)))
	}()

	wt.klog = newKernelLogProbe(cfg)
	wt.baseline()
	wt.gpu0 = probeGPU(cfg)
	wt.aer0 = probeAER(cfg.sysfsRoot)
	wt.nic0 = probeNIC(cfg.sysfsRoot)
	wt.amd0 = probeAMD(cfg.sysfsRoot)
	wt.edac0 = probeEDAC(cfg.sysfsRoot)
	wt.prev, wt.prevAt = watchCounters(wt.aer0, wt.nic0, wt.amd0, wt.edac0), wt.started
	wt.prevEDAC = wt.edac0

	gpu, aer, nic, amd, edac := wt.gpu0, wt.aer0, wt.nic0, wt.amd0, wt.edac0
	code = wt.report(w, gpu, aer, nic, amd, edac, true)
	next := cfg.now().Add(wc.interval)
	for {
		stopping := stop()
		wt.drain()
		if stopping || !cfg.now().Before(next) {
			gpu = probeGPU(cfg)
			aer = probeAER(cfg.sysfsRoot)
			nic = probeNIC(cfg.sysfsRoot)
			amd = probeAMD(cfg.sysfsRoot)
			edac = probeEDAC(cfg.sysfsRoot)
			wt.counterEvents(aer, nic, amd, edac)
			code = wt.report(w, gpu, aer, nic, amd, edac, false)
			next = cfg.now().Add(wc.interval)
		}
		if stopping {
			return code
		}
		cfg.sleep(watchDrainEvery)
	}
}

// baseline takes the first drain of the log. With a `since` the kernel's clock
// can be mapped onto, records at or after it belong to the WINDOW — the run
// started before this pod did, and the gap is exactly where a first test's
// fault would otherwise be filed as pre-existing. Everything else, and
// everything from a source with no timestamps, is pre-existing.
func (wt *watcher) baseline() {
	k := wt.klog
	if !k.available {
		return
	}
	split := !wt.wc.since.IsZero() && wt.bootOK
	err := k.scanRecords(func(r kmwRecord) {
		if split && r.Stamped && !wt.recordTime(r).Before(wt.wc.since) {
			wt.observe(r)
			return
		}
		k.pre.t.Add(r)
	})
	if err != nil {
		k.dropped = true
		return
	}
	k.baselineOK, k.windowOK = true, true
}

// drain folds whatever reached the log since the last drain into the window.
//
// One failed drain spoils the window for the rest of the run: records were
// lost, so every windowed counter from here on is a floor, and a floor
// published as a count is the zero-nobody-measured this runner exists to
// refuse. The counters are then omitted (fail closed) and xid_log_dropped says
// why.
func (wt *watcher) drain() {
	k := wt.klog
	if !k.available || !k.baselineOK {
		return
	}
	if err := k.scanRecords(wt.observe); err != nil {
		if !k.dropped || k.windowOK {
			wt.changed = true
		}
		k.dropped, k.windowOK = true, false
	}
}

func (wt *watcher) recordTime(r kmwRecord) time.Time {
	if r.Stamped && wt.bootOK {
		return wt.boot.Add(time.Duration(r.Usec) * time.Microsecond).UTC()
	}
	return wt.cfg.now().UTC()
}

// observe counts one in-window record and keeps it as an event if it matched.
func (wt *watcher) observe(r kmwRecord) {
	wt.klog.win.t.Add(r)
	var one kmwTally
	one.Add(r)
	if len(one.Events) == 0 {
		return
	}
	e := one.Events[0]
	source := "kernlog"
	if e.Stamped {
		source = "kmsg"
	}
	wt.addEvent(faultEvent{
		Time:     wt.recordTime(r),
		Source:   source,
		Seq:      e.Seq,
		Severity: e.Severity,
		Classes:  []string{e.Class},
		Device:   e.BDF,
		Code:     e.Code,
		Detail:   clampDetail(e.Line),
	})
}

func (wt *watcher) addEvent(e faultEvent) {
	wt.changed = true
	if len(wt.events) >= maxWatchEvents {
		wt.eventsDropped++
		return
	}
	wt.events = append(wt.events, e)
}

func clampDetail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxEventDetail {
		return s
	}
	cut := maxEventDetail
	for cut > 0 && cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut-- // never split a UTF-8 sequence
	}
	return s[:cut] + "…"
}

// watchCounters is every sysfs counter whose MOVEMENT is an event in its own
// right: the link-level and memory faults that never reach the kernel log on a
// firmware-first platform, or reach it only as a heuristic line. A counter that
// could not be read is absent, so it can never "move" by being read once.
func watchCounters(aer aerSample, nic nicSample, amd amdSample, edac edacSample) map[string]int64 {
	m := map[string]int64{}
	if aer.haveCorrectable {
		m["pcie_aer_correctable"] = aer.correctable
	}
	if aer.haveNonfatal {
		m["pcie_aer_nonfatal"] = aer.nonfatal
	}
	if aer.haveFatal {
		m["pcie_aer_fatal"] = aer.fatal
	}
	if n, ok := nic.linkDownTotal(); ok {
		m["nic_link_down"] = n
	}
	if amd.read {
		m["amdgpu_ras_uncorrected"] = amd.uncorrected
		m["amdgpu_ras_corrected"] = amd.corrected
	}
	if edac.err == nil {
		for mc, c := range edac.controllers {
			m[edacKey(mc)+"_ue"] = int64(c.ue)
			m[edacKey(mc)+"_ce"] = int64(c.ce)
		}
	}
	return m
}

// counterSeverity is what one increment of each sysfs counter means, in the
// ONE severity vocabulary every fault event uses: pkg/kernsig's info, warn and
// fatal, the same words a kernel-log event carries. A counter's movement and
// the kernel line that reports the same fault therefore read the same, and the
// mapping is taken from the kernsig row for that line wherever one exists:
//
//	counter                  severity  kernsig row describing the same event
//	pcie_aer_correctable     info      aer_corrected (Info)
//	pcie_aer_nonfatal        warn      aer_uncorrected (Warn)
//	pcie_aer_fatal           fatal     aer_uncorrected_fatal (Fatal)
//	amdgpu_ras_corrected     info      (corrected: the repair worked)
//	amdgpu_ras_uncorrected   fatal     ras_uncorrectable (Fatal)
//	edac_mc<N>_ce            info      edac_ce (Info)
//	edac_mc<N>_ue            warn      edac_ue (Warn)
//	nic_link_down            warn      none; a flap is worth a human's eyes
//
// The words the sysfs counters used to be described in — corrected,
// uncorrected, fault — are what the counter NAMES already say, so they are
// not repeated as a second severity scale. Severity is a label for a human
// reading the timeline and never gates: what gates is the counter, judged by
// the profile's thresholds (edac_ue_delta, nic_link_down and the AER totals
// gate whatever their events are labelled).
//
// The values are zz_kernsig.go's own kmwSeverity constants, rendered by its
// String method, so the two sides cannot spell a level differently.
var counterSeverity = map[string]kmwSeverity{
	"pcie_aer_correctable":   kmwSevInfo,
	"pcie_aer_nonfatal":      kmwSevWarn,
	"pcie_aer_fatal":         kmwSevFatal,
	"nic_link_down":          kmwSevWarn,
	"amdgpu_ras_uncorrected": kmwSevFatal,
	"amdgpu_ras_corrected":   kmwSevInfo,
}

// severityOf adds the per-controller EDAC counters, whose names carry the
// controller, to the fixed table.
func severityOf(name string) string {
	if strings.HasPrefix(name, "edac_") {
		if strings.HasSuffix(name, "_ue") {
			return kmwSevWarn.String()
		}
		return kmwSevInfo.String()
	}
	return counterSeverity[name].String()
}

// counterEvents turns counter movement between two reads into events. The
// event is stamped with the moment it was SEEN, and its detail names the
// interval it happened in, because a sysfs counter says how much and never
// when.
func (wt *watcher) counterEvents(aer aerSample, nic nicSample, amd amdSample, edac edacSample) {
	now := wt.cfg.now().UTC()
	cur := watchCounters(aer, nic, amd, edac)
	for _, name := range sortedKeys(cur) {
		before, had := wt.prev[name]
		if !had || cur[name] <= before {
			continue
		}
		e := faultEvent{
			Time:     now,
			Source:   "counter",
			Severity: severityOf(name),
			Classes:  []string{strings.ReplaceAll(name, "_", "-")},
			Detail: fmt.Sprintf("%s rose by %d (to %d) between %s and %s", name, cur[name]-before, cur[name],
				wt.prevAt.UTC().Format(time.RFC3339), now.Format(time.RFC3339)),
		}
		if mc, ok := edacController(name); ok {
			// The slot is what a technician pulls; name it when the driver can.
			e.Device = mc
			if slots := edacSlotsMoved(mc, wt.prevEDAC, edac); slots != "" {
				e.Detail = clampDetail(e.Detail + ": " + slots)
			}
		}
		wt.addEvent(e)
	}
	wt.prev, wt.prevAt = cur, now
	if edac.err == nil {
		wt.prevEDAC = edac
	}
}

func sortedKeys(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// report prints a block when anything in it changed, and a heartbeat when
// nothing did. It returns the exit code the block decides.
func (wt *watcher) report(w io.Writer, gpu gpuSample, aer aerSample, nic nicSample, amd amdSample, edac edacSample, first bool) int {
	out := newEmitter()
	out.set("host_health_version", emissionVersion)
	out.set("host_health_mode", "watch")
	out.setInt(keyWatchStarted, wt.started.Unix())
	if !wt.wc.since.IsZero() && wt.bootOK {
		out.setInt(keyWatchSince, wt.wc.since.Unix())
	}
	wt.klog.emit(out)
	emitGPU(out, wt.gpu0, gpu)
	emitAMD(out, wt.amd0, amd)
	emitAER(out, wt.aer0, aer)
	emitNIC(out, wt.nic0, nic)
	emitFabricCounters(out, wt.nic0, nic)
	reconcilePCIeReplay(out, wt.gpu0, gpu, wt.aer0, aer)
	emitEDAC(out.set, wt.edac0, edac)
	out.setInt("fault_watch_events", int64(len(wt.events))+wt.eventsDropped)
	if wt.eventsDropped > 0 {
		out.setInt("fault_watch_events_unlisted", wt.eventsDropped)
	}
	code, verdict := decide(out)
	out.setInt(keyWatchExit, int64(code))
	out.set("node_ready", strconv.FormatBool(code == exitPass))

	var body strings.Builder
	out.writeTo(&body)
	body.WriteString("-----BEGIN BURNIN ARTIFACT " + faultWatchEventsArtifact + " application/x-ndjson-----\n")
	for _, e := range wt.events {
		b, err := json.Marshal(e)
		if err != nil {
			continue
		}
		body.Write(b)
		body.WriteByte('\n')
	}
	body.WriteString("-----END BURNIN ARTIFACT-----\n")
	body.WriteString(verdict + "\n")

	through := wt.cfg.now().Unix()
	if first || wt.changed || body.String() != wt.lastBlock || wt.heartbeats >= maxHeartbeatsPerBlock {
		fmt.Fprintln(w, faultWatchBlockMarker)
		// through goes INSIDE the block too, so a block with no heartbeat
		// after it still says how far it reaches.
		fmt.Fprintf(w, "%s=%d\n", keyWatchThrough, through)
		writeBlockLines(w, body.String())
		wt.lastBlock = body.String()
		wt.changed = false
		wt.heartbeats = 0
		return code
	}
	fmt.Fprintf(w, "%s=%d\n", keyWatchThrough, through)
	wt.heartbeats++
	return code
}

// writeBlockLines prints a composed block one line at a time, each through
// flatten. Every line is one line already (the emitter sanitises its values
// and json.Marshal escapes control characters); flattening each line on the way
// out keeps that true whatever a later edit appends to the block.
func writeBlockLines(w io.Writer, block string) {
	for _, line := range strings.Split(strings.TrimSuffix(block, "\n"), "\n") {
		fmt.Fprintln(w, flatten(line))
	}
}

// edacSlotsMoved names the slots whose counters grew, with their labels, for
// a fault event's detail.
func edacSlotsMoved(mc string, before, after edacSample) string {
	var parts []string
	for _, slot := range sortedNames(after.detail) {
		if !strings.HasPrefix(slot, mc+"/") {
			continue
		}
		b, had := before.detail[slot]
		g, ok := edacGrowth(b, after.detail[slot])
		if !had || !ok || (g.ce == 0 && g.ue == 0) {
			continue
		}
		label := after.labels[slot]
		if label == "" {
			label = "unlabelled"
		}
		parts = append(parts, fmt.Sprintf("%s (%s) ce +%d ue +%d", slot, label, g.ce, g.ue))
	}
	return strings.Join(parts, "; ")
}

// edacController recovers "mc0" from a watch counter name "edac_mc0_ue".
func edacController(counter string) (string, bool) {
	rest, ok := strings.CutPrefix(counter, "edac_")
	if !ok {
		return "", false
	}
	mc, _, ok := strings.Cut(rest, "_")
	return mc, ok
}
