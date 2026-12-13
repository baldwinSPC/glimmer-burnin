package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// watchFixture is the e2e fixture with a controllable clock and a /proc/uptime,
// so a test can say exactly when a kernel record happened in wall time.
type watchFixture struct {
	*e2eFixture
	now   time.Time
	wc    watchConfig
	ticks int
	// during, when set, runs on every sleep: how a test makes something happen
	// while the watcher is watching.
	during func(tick int)
}

// The kernel has been up for exactly 1000 s at t0, so a record stamped
// usec=U happened at t0 - 1000s + U.
var watchT0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	f := &watchFixture{e2eFixture: newE2EFixture(t, healthyGPU(), "0"), now: watchT0}
	proc := t.TempDir()
	mustWrite(t, filepath.Join(proc, "uptime"), "1000.00 4000.00\n")
	f.wc = watchConfig{enabled: true, interval: 10 * time.Second, procRoot: proc}
	f.cfg.now = func() time.Time { return f.now }
	f.cfg.sleep = func(d time.Duration) {
		f.now = f.now.Add(d)
		f.ticks++
		if f.during != nil {
			f.during(f.ticks)
		}
	}
	return f
}

// kmsgAt renders a /dev/kmsg record that happened at wall time at.
func kmsgAt(seq int, at time.Time, msg string) string {
	usec := at.Sub(watchT0.Add(-1000*time.Second)) / time.Microsecond
	return "3," + strconv.Itoa(seq) + "," + strconv.Itoa(int(usec)) + ",-;" + msg + "\n"
}

func (f *watchFixture) watch(t *testing.T, stopAfterTicks int) (string, int) {
	t.Helper()
	var buf bytes.Buffer
	code := watch(f.cfg, f.wc, &buf, func() bool { return f.ticks >= stopAfterTicks })
	return buf.String(), code
}

// The protocol strings are restated here because the runner is stdlib-only;
// they must be the ones the operator reads.
func TestWatchProtocolMatchesPkgRunner(t *testing.T) {
	pairs := map[string]string{
		faultWatchBlockMarker:    runner.FaultWatchBlockMarker,
		faultWatchEventsArtifact: runner.FaultWatchEventsArtifact,
		keyWatchStarted:          runner.FaultWatchStartedKey,
		keyWatchThrough:          runner.FaultWatchThroughKey,
		keyWatchSince:            runner.FaultWatchSinceKey,
		keyWatchExit:             runner.FaultWatchExitKey,
	}
	for here, there := range pairs {
		if here != there {
			t.Errorf("host-health says %q, pkg/runner says %q", here, there)
		}
	}
}

// The whole point of #717: an Xid that happens while a LATER test runs is in
// the watch's window, gated, and carries the moment it happened.
func TestWatchCountsAFaultDuringTheRunAndStampsIt(t *testing.T) {
	f := newWatchFixture(t)
	f.wc.since = watchT0.Add(-30 * time.Second)
	xidAt := watchT0.Add(20 * time.Second)
	f.during = func(tick int) {
		if tick == 5 {
			appendTo(t, f.kmsgPath, kmsgAt(50, xidAt, "NVRM: Xid (PCI:0000:01:00): 79, pid=1, GPU has fallen off the bus."))
		}
	}
	out, code := f.watch(t, 20)
	if code != exitFail {
		t.Fatalf("exit = %d, want %d (an Xid in the window is a gated fault)\n%s", code, exitFail, out)
	}
	rep, ok := runner.ParseFaultWatch("host-health", out)
	if !ok {
		t.Fatalf("no block in the output:\n%s", out)
	}
	if got := rep.Result.Metrics["xidEvents"]; got != "1" {
		t.Errorf("xidEvents = %q, want 1", got)
	}
	if rep.Result.Verdict != runner.VerdictFail {
		t.Errorf("verdict = %v, want Fail", rep.Result.Verdict)
	}
	if len(rep.Events) != 1 {
		t.Fatalf("events = %+v, want exactly the Xid", rep.Events)
	}
	ev := rep.Events[0]
	if !ev.Time.Equal(xidAt) {
		t.Errorf("event time = %s, want the kernel's own %s", ev.Time, xidAt)
	}
	if ev.Code != 79 || ev.Source != "kmsg" || ev.Device != "0000:01:00" || ev.Severity != "fatal" {
		t.Errorf("event = %+v, want Xid 79 from kmsg on 0000:01:00, fatal", ev)
	}
	if !rep.Through.After(xidAt) {
		t.Errorf("through = %s, must reach past the fault at %s", rep.Through, xidAt)
	}
	if !rep.Started.Equal(watchT0) {
		t.Errorf("started = %s, want %s", rep.Started, watchT0)
	}
}

// The run starts before the watcher pod does. A fault in that gap belongs to
// the run, and one from before the run is pre-existing — the kernel's own
// timestamps, not the order of reading, decide which.
func TestWatchSinceSplitsTheRingByTheKernelsClock(t *testing.T) {
	f := newWatchFixture(t)
	appendTo(t, f.kmsgPath, kmsgAt(10, watchT0.Add(-2*time.Hour), "NVRM: Xid (PCI:0000:01:00): 13, Graphics Exception"))
	appendTo(t, f.kmsgPath, kmsgAt(11, watchT0.Add(-5*time.Second), "NVRM: Xid (PCI:0000:02:00): 48, DBE"))
	f.wc.since = watchT0.Add(-60 * time.Second)

	out, _ := f.watch(t, 1)
	rep, ok := runner.ParseFaultWatch("host-health", out)
	if !ok {
		t.Fatalf("no block:\n%s", out)
	}
	if got := rep.Result.Metrics["xidEvents"]; got != "1" {
		t.Errorf("xidEvents = %q, want 1 (the Xid after the run started)", got)
	}
	if got := rep.Result.Metrics["xidPreexisting"]; got != "1" {
		t.Errorf("xidPreexisting = %q, want 1 (the Xid two hours before)", got)
	}
	if len(rep.Events) != 1 || rep.Events[0].Code != 48 {
		t.Errorf("events = %+v, want only the in-run Xid 48", rep.Events)
	}
	if _, has := rep.Result.Metrics[runner.FaultWatchMetricName(runner.FaultWatchSinceKey)]; !has {
		t.Error("a watch that honoured since must say so")
	}
}

// Without a usable clock mapping the ring cannot be split, so all of it is
// pre-existing and the block does not claim a since it could not honour.
func TestWatchWithoutUptimeDoesNotClaimSince(t *testing.T) {
	f := newWatchFixture(t)
	f.wc.procRoot = t.TempDir() // no uptime file
	f.wc.since = watchT0.Add(-60 * time.Second)
	appendTo(t, f.kmsgPath, kmsgAt(11, watchT0.Add(-5*time.Second), "NVRM: Xid (PCI:0000:02:00): 48, DBE"))
	out, _ := f.watch(t, 1)
	rep, _ := runner.ParseFaultWatch("host-health", out)
	if got := rep.Result.Metrics["xidPreexisting"]; got != "1" {
		t.Errorf("xidPreexisting = %q, want 1", got)
	}
	if _, has := rep.Result.Metrics[runner.FaultWatchMetricName(runner.FaultWatchSinceKey)]; has {
		t.Error("since was not honoured and must not be claimed")
	}
}

// A quiet node must not grow its log by a whole block every interval: one
// block, then heartbeats that only move `through` forward.
func TestWatchPrintsHeartbeatsWhenNothingChanged(t *testing.T) {
	f := newWatchFixture(t)
	out, code := f.watch(t, 30) // 60 s at 2 s per drain, 10 s per snapshot
	if code != exitPass {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	if n := strings.Count(out, faultWatchBlockMarker+"\n"); n != 1 {
		t.Errorf("%d blocks, want 1 on a node where nothing changed\n%s", n, out)
	}
	if n := strings.Count(out, keyWatchThrough+"="); n < 6 {
		t.Errorf("%d through lines, want one per snapshot", n)
	}
	rep, _ := runner.ParseFaultWatch("host-health", out)
	if want := f.now.Unix(); rep.Through.Unix() != want {
		t.Errorf("through = %d, want the last snapshot %d", rep.Through.Unix(), want)
	}
	if rep.Result.Message != "HOST_HEALTH_OK" {
		t.Errorf("message = %q, want the block's verdict line, not a heartbeat", rep.Result.Message)
	}
}

// A quiet node over a long run (#1025): the operator reads only the last
// 2000 lines, so after more than 2000 heartbeats a block must still be in that
// tail, or a clean node is recorded as unwatched. Blocks are reprinted
// unchanged often enough to stay in the window, and no more often than that.
func TestWatchKeepsABlockInTheTailOverALongQuietRun(t *testing.T) {
	const operatorTailLines = 2000 // internal/controller.LogTailLines
	f := newWatchFixture(t)
	snapshots := 2200
	ticksPerSnapshot := int(f.wc.interval / watchDrainEvery)
	out, code := f.watch(t, snapshots*ticksPerSnapshot)
	if code != exitPass {
		t.Fatalf("exit = %d, want 0", code)
	}
	blocks := strings.Count(out, faultWatchBlockMarker+"\n")
	if n := strings.Count(out, keyWatchThrough+"=") - blocks; n <= operatorTailLines {
		t.Fatalf("only %d heartbeats; the test must outrun the operator's tail", n)
	}
	if most := snapshots/maxHeartbeatsPerBlock + 2; blocks < 2 || blocks > most {
		t.Errorf("%d blocks over %d snapshots, want between 2 and %d", blocks, snapshots, most)
	}

	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	tail := strings.Join(lines[len(lines)-operatorTailLines:], "\n") + "\n"
	rep, ok := runner.ParseFaultWatch("host-health", tail)
	if !ok {
		t.Fatal("no block in the operator's last 2000 lines: a clean node would be recorded as unwatched")
	}
	if want := f.now.Unix(); rep.Through.Unix() != want {
		t.Errorf("through = %d, want the last snapshot %d", rep.Through.Unix(), want)
	}
	if rep.Result.Verdict != runner.VerdictPass || rep.Result.Message != "HOST_HEALTH_OK" {
		t.Errorf("verdict = %v %q, want the reprinted block's Pass", rep.Result.Verdict, rep.Result.Message)
	}
	if !rep.Started.Equal(watchT0) {
		t.Errorf("started = %s, want %s: a reprinted block is cumulative over the whole run", rep.Started, watchT0)
	}
}

// A sysfs counter that moves is an event too — the link-level faults a
// firmware-first platform never prints a kernel line for.
func TestWatchTurnsCounterMovementIntoAnEvent(t *testing.T) {
	f := newWatchFixture(t)
	aerFatal := filepath.Join(f.cfg.sysfsRoot, "bus", "pci", "devices", "0000:01:00.0", "aer_dev_fatal")
	f.during = func(tick int) {
		if tick == 7 {
			mustWrite(t, aerFatal, "Undefined 0\nSurpriseDownError 2\n")
		}
	}
	out, _ := f.watch(t, 12)
	rep, ok := runner.ParseFaultWatch("host-health", out)
	if !ok {
		t.Fatalf("no block:\n%s", out)
	}
	if got := rep.Result.Metrics["pcieAerFatal"]; got != "2" {
		t.Errorf("pcieAerFatal = %q, want 2 over the whole watch", got)
	}
	var found bool
	for _, e := range rep.Events {
		if e.Source == "counter" && e.Severity == "fatal" && strings.Contains(e.Detail, "pcie_aer_fatal rose by 2") {
			found = true
		}
	}
	if !found {
		t.Errorf("no counter event for the AER fatal movement: %+v", rep.Events)
	}
}

// failingLog drains once and then fails, which is a ring overrun mid-run.
type failingLog struct{ calls int }

func (f *failingLog) scan(func(string)) error {
	f.calls++
	if f.calls > 1 {
		return errors.New("EPIPE")
	}
	return nil
}
func (f *failingLog) close() {}

// A drain that fails mid-run RETRACTS the windowed counters: a new block is
// printed without them, so the operator's read of the last block cannot find
// the stale clean count from before the loss.
func TestWatchRetractsCountersWhenTheLogIsLost(t *testing.T) {
	f := newWatchFixture(t)
	f.cfg.kmsgPath = ""
	f.cfg.kernLogPaths = nil
	var buf bytes.Buffer
	// Drive the watcher by hand so the source can be swapped for one that fails.
	wt := &watcher{cfg: f.cfg, wc: f.wc, started: f.now}
	wt.klog = &kernelLogProbe{src: &failingLog{}, source: "kmsg", available: true}
	wt.baseline()
	wt.report(&buf, gpuSample{}, aerSample{}, nicSample{}, amdSample{}, edacSample{}, true)
	if !strings.Contains(buf.String(), keyXidCount+"=0") {
		t.Fatalf("first block should carry a measured zero:\n%s", buf.String())
	}
	wt.drain()
	wt.report(&buf, gpuSample{}, aerSample{}, nicSample{}, amdSample{}, edacSample{}, false)

	rep, ok := runner.ParseFaultWatch("host-health", buf.String())
	if !ok {
		t.Fatal("no block")
	}
	if v, has := rep.Result.Printed()["xidEvents"]; has {
		t.Errorf("xidEvents = %q after the log was lost; it must be absent from the last block", v)
	}
	if rep.Result.Printed()["xidLogDropped"] != "1" {
		t.Errorf("xidLogDropped = %q, want 1", rep.Result.Printed()["xidLogDropped"])
	}
}

// Every key a watch block prints is a legal canonical name, and none collide.
func TestWatchEmittedNamesObeyTheContract(t *testing.T) {
	f := newWatchFixture(t)
	f.during = func(tick int) {
		if tick == 1 {
			appendTo(t, f.kmsgPath, kmsgAt(70, watchT0.Add(time.Second), "NVRM: Xid (PCI:0000:01:00): 48, DBE"))
		}
	}
	out, _ := f.watch(t, 6)
	rep, _ := runner.ParseFaultWatch("host-health", out)
	if len(rep.Result.InvalidNames) != 0 {
		t.Errorf("invalid names: %v", rep.Result.InvalidNames)
	}
	if rep.EventsUnparsed != 0 {
		t.Errorf("%d event lines did not parse", rep.EventsUnparsed)
	}
	for _, a := range rep.Result.Artifacts {
		if a.Name == faultWatchEventsArtifact {
			t.Error("the events artifact must be lifted into Events, not left as an artifact")
		}
	}
}
