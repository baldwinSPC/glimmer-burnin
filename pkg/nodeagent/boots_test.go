package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func procWithBootAt(t *testing.T, id string, btime time.Time) string {
	t.Helper()
	proc := procWithBoot(t, id)
	stat := "cpu  1 0 1 1 0 0 0 0 0 0\nbtime " + strconv.FormatInt(btime.Unix(), 10) + "\n"
	if err := os.WriteFile(filepath.Join(proc, "stat"), []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
	return proc
}

// boot starts an agent on a boot at a time, samples once and, when clean,
// persists the clean stop Run would.
func boot(t *testing.T, state, id string, at time.Time, clean bool) *Agent {
	t.Helper()
	now := at.Add(time.Minute)
	a := New(Config{
		StateDir: state, Host: hostOpts(t.TempDir(), procWithBootAt(t, id, at)), SMI: noSMI,
		Now: func() time.Time { return now },
	})
	if err := a.Sample(context.Background()); err != nil {
		t.Fatal(err)
	}
	if clean {
		a.mu.Lock()
		a.snap.Heartbeat.CleanStop = true
		s := a.snap
		a.mu.Unlock()
		if err := persist(state, s); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

// The issue's "a hard-locked node leaves evidence" as RUN evidence: a lock-up
// is carried from boot to boot, a clean reboot and an agent restart are not
// counted, and only stops since the run's start are.
func TestBootRecordCountsUncleanStopsAcrossBoots(t *testing.T) {
	state := t.TempDir()
	t0 := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	boot(t, state, "boot-a", t0, false)                       // the record begins; boot-a locks up
	boot(t, state, "boot-b", t0.Add(1*time.Hour), true)       // came back; then a clean reboot
	boot(t, state, "boot-c", t0.Add(2*time.Hour), false)      // clean before; then a lock-up
	boot(t, state, "boot-c", t0.Add(2*time.Hour), false)      // the agent restarted in boot-c
	d := boot(t, state, "boot-d", t0.Add(3*time.Hour), false) // came back

	h := d.Snapshot().Boots
	if h.Unavailable != "" || !h.Since.Equal(t0.Add(time.Minute)) {
		t.Fatalf("record = %+v, want whole since boot-a's agent started", h)
	}
	if len(h.UncleanStops) != 2 || h.UncleanStops[0].BootID != "boot-a" || h.UncleanStops[1].BootID != "boot-c" {
		t.Fatalf("unclean stops = %+v, want boot-a and boot-c", h.UncleanStops)
	}
	if s := h.UncleanStops[1]; !s.NextBoot.Equal(t0.Add(3*time.Hour)) || !s.LastHeartbeat.Equal(t0.Add(2*time.Hour+time.Minute)) {
		t.Errorf("boot-c's stop = %+v, want its last heartbeat and boot-d's btime", s)
	}

	for _, c := range []struct {
		since time.Time
		want  int
	}{
		{t0.Add(time.Minute), 2},               // a run that began with the record
		{t0.Add(90 * time.Minute), 1},          // after boot-a came back
		{t0.Add(3 * time.Hour), 1},             // boot-d's own start: counted, the stop cannot be placed more exactly
		{t0.Add(3*time.Hour + time.Second), 0}, // after the last reboot
	} {
		if n, why := h.UncleanStopsSince(c.since); why != "" || n != c.want {
			t.Errorf("since %s: %d %q, want %d", c.since, n, why, c.want)
		}
	}
}

// Every way the record cannot cover the run omits the count, never zero.
func TestBootRecordFailsClosed(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	run := t0.Add(-time.Hour)

	// A new install: the record begins after the run did.
	fresh := boot(t, t.TempDir(), "boot-a", t0, false).Snapshot().Boots
	if _, why := fresh.UncleanStopsSince(run); !strings.Contains(why, "after the run started") {
		t.Errorf("fresh record: %q", why)
	}

	// A state file that does not parse is a new record, not a clean history.
	state := t.TempDir()
	boot(t, state, "boot-a", run, false)
	if err := os.WriteFile(filepath.Join(state, stateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	lost := boot(t, state, "boot-b", t0, false).Snapshot().Boots
	if _, why := lost.UncleanStopsSince(run); why == "" {
		t.Errorf("a lost state file still claims coverage: %+v", lost)
	}

	// No boot id: reboots cannot be told apart.
	noID := New(Config{StateDir: t.TempDir(), Host: hostOpts(t.TempDir(), t.TempDir()), SMI: noSMI}).Snapshot().Boots
	if _, why := noID.UncleanStopsSince(run); !strings.Contains(why, "boot id") {
		t.Errorf("no boot id: %+v %q", noID, why)
	}

	// No run start given.
	if _, why := (BootHistory{Since: run}).UncleanStopsSince(time.Time{}); why == "" {
		t.Error("a window with no run start was given a count")
	}

	// A snapshot persisted before the record existed starts one.
	old := &Snapshot{Schema: Schema, Heartbeat: Heartbeat{BootID: "boot-a", SampledAt: run}}
	if h := nextHistory(old, "boot-b", t0, t0); !h.Since.Equal(t0) || len(h.UncleanStops) != 0 {
		t.Errorf("record from a pre-record snapshot = %+v", h)
	}
}

// Past the bound the oldest stop goes, and the record is whole only after it.
func TestBootRecordOverflowNarrowsItsCoverage(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	prev := &Snapshot{Schema: Schema, Heartbeat: Heartbeat{BootID: "b0"}, Boots: BootHistory{Since: t0}}
	for i := 1; i <= maxUncleanStops+1; i++ {
		at := t0.Add(time.Duration(i) * time.Hour)
		h := nextHistory(prev, "b"+strconv.Itoa(i), at, at)
		prev = &Snapshot{Schema: Schema, Heartbeat: Heartbeat{BootID: "b" + strconv.Itoa(i), SampledAt: at.Add(time.Minute)}, Boots: h}
	}
	h := prev.Boots
	if len(h.UncleanStops) != maxUncleanStops || !h.Since.Equal(t0.Add(time.Hour)) {
		t.Fatalf("overflowed record: since %s with %d stops", h.Since, len(h.UncleanStops))
	}
	if _, why := h.UncleanStopsSince(t0); why == "" {
		t.Error("a record that dropped a stop still covers a run from before it")
	}
	if n, why := h.UncleanStopsSince(t0.Add(time.Hour)); why != "" || n != maxUncleanStops {
		t.Errorf("since the drop: %d %q", n, why)
	}
}

// Over the socket: a window opened with the run's start reports the count,
// one opened without it does not, and one the record cannot cover omits it
// with the reason.
func TestWindowReportsUncleanStopsForTheRun(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	hist := BootHistory{Since: t0, UncleanStops: []UncleanStop{{BootID: "boot-a", LastHeartbeat: t0.Add(time.Hour), NextBoot: t0.Add(2 * time.Hour)}}}
	a, c := windowAgent(t, nil)
	a.mu.Lock()
	a.snap.Boots = hist
	a.mu.Unlock()
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		since  time.Time
		want   string
		reason string
	}{
		{"run spans the lock-up", t0.Add(30 * time.Minute), "1", ""},
		{"run after it", t0.Add(3 * time.Hour), "0", ""},
		{"run before the record", t0.Add(-time.Hour), "", "after the run started"},
		{"no run start", time.Time{}, "", ""},
	} {
		w, err := c.OpenWindow(ctx, "soak", 1, tc.since)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.CloseWindow(ctx, w.ID)
		if err != nil {
			t.Fatal(err)
		}
		got, has := res.Metrics[UncleanStopsMetric]
		if got != tc.want || has != (tc.want != "") {
			t.Errorf("%s: %s = %q (present %v), want %q", tc.name, UncleanStopsMetric, got, has, tc.want)
		}
		if tc.reason != "" && !strings.Contains(res.Reasons[UncleanStopsMetric], tc.reason) {
			t.Errorf("%s: reason %q, want one naming %q", tc.name, res.Reasons[UncleanStopsMetric], tc.reason)
		}
	}
}

func TestUncleanStopsIsARegisteredNodeMetric(t *testing.T) {
	m, ok := contract.Lookup(UncleanStopsMetric)
	if !ok || m.Aggregation != contract.AggMax || !m.FaultCounter {
		t.Fatalf("%s = %+v, %v; want a registered Max fault counter (each window reports the run so far)", UncleanStopsMetric, m, ok)
	}
	found := false
	for _, n := range contract.NodeTelemetryMetrics() {
		found = found || n == UncleanStopsMetric
	}
	if !found {
		t.Errorf("%s is not a node metric, so the operator would refuse it from the sidecar", UncleanStopsMetric)
	}
}
