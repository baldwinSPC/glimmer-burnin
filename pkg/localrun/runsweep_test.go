package localrun

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunContainers is a runtime holding labelled containers. createAfter,
// when set, is a container whose create lands only after the first look has
// been answered and cleaned up: a killed session's client still pulling or
// creating when the resume began.
type fakeRunContainers struct {
	mu          sync.Mutex
	running     map[string]string // name -> run id
	createAfter string
	createRun   string
	createdAt   chan struct{}
	looks       int
	stopped     []string
	listErr     error
}

func (f *fakeRunContainers) ListRun(runID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.looks++
	if f.listErr != nil {
		return nil, f.listErr
	}
	var names []string
	for n, id := range f.running {
		if id == runID {
			names = append(names, n)
		}
	}
	if f.looks == 1 && f.createAfter != "" {
		// The create completes moments after this answer, and after the
		// cleanup of what it listed.
		go func() {
			time.Sleep(20 * time.Millisecond)
			f.mu.Lock()
			f.running[f.createAfter] = f.createRun
			f.mu.Unlock()
			close(f.createdAt)
		}()
	}
	return names, nil
}

func (f *fakeRunContainers) StopContainer(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, name)
	delete(f.running, name)
	return "killed container " + name, true
}

func (f *fakeRunContainers) isRunning(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.running[name]
	return ok
}

// #1011: a container created after the resume's first cleanup is found by its
// label once the create window has passed, stopped before SweepRun returns
// (so before resumed work starts), and recorded as an orphan.
func TestSweepRunStopsAContainerCreatedAfterTheFirstCleanup(t *testing.T) {
	f := &fakeRunContainers{
		running:     map[string]string{"burnin-left": "run-1", "other-run": "run-2"},
		createAfter: "burnin-late",
		createRun:   "run-1",
		createdAt:   make(chan struct{}),
	}
	started := time.Now()
	s := SweepRun(context.Background(), f, "run-1", started, 300*time.Millisecond, time.Now)

	select {
	case <-f.createdAt:
	default:
		t.Fatal("SweepRun returned before the late create landed; the window was not waited out")
	}
	if f.isRunning("burnin-late") {
		t.Fatal("the container created after the first cleanup is still running beside the resumed run")
	}
	if f.isRunning("burnin-left") || !f.isRunning("other-run") {
		t.Errorf("stopped %v; want exactly this run's containers stopped", f.stopped)
	}
	if len(s.Stopped) != 1 || !strings.Contains(s.Stopped[0], "burnin-left") {
		t.Errorf("first look %v; want the container left running", s.Stopped)
	}
	if len(s.Orphans) != 1 || !strings.Contains(s.Orphans[0], "burnin-late") {
		t.Errorf("orphans %v; want the late-created container recorded as one", s.Orphans)
	}
	if s.Unconfirmed || len(s.Errors) > 0 || s.Empty() {
		t.Errorf("sweep %+v; want a confirmed, recorded sweep", s)
	}
}

// A resume with no attempt in flight has no create to wait for.
func TestSweepRunWithNothingInFlightLooksOnceAndDoesNotWait(t *testing.T) {
	f := &fakeRunContainers{running: map[string]string{"burnin-left": "run-1"}}
	begun := time.Now()
	s := SweepRun(context.Background(), f, "run-1", time.Time{}, time.Hour, time.Now)
	if time.Since(begun) > 10*time.Second || f.looks != 1 {
		t.Fatalf("looked %d time(s) in %s; want one look and no wait with nothing in flight", f.looks, time.Since(begun))
	}
	if len(s.Stopped) != 1 || len(s.Orphans) != 0 {
		t.Errorf("sweep %+v; want the one container stopped", s)
	}
}

func TestSweepRunDoesNotWaitOutAWindowThatHasPassed(t *testing.T) {
	f := &fakeRunContainers{running: map[string]string{}}
	begun := time.Now()
	s := SweepRun(context.Background(), f, "run-1", begun.Add(-2*time.Hour), time.Hour, time.Now)
	if time.Since(begun) > 10*time.Second || f.looks != 2 {
		t.Fatalf("looked %d time(s) in %s; want two looks and no wait", f.looks, time.Since(begun))
	}
	if !s.Empty() {
		t.Errorf("sweep %+v; want nothing found", s)
	}
}

func TestSweepRunRecordsAFailedLookup(t *testing.T) {
	f := &fakeRunContainers{running: map[string]string{}, listErr: errors.New("daemon down")}
	s := SweepRun(context.Background(), f, "run-1", time.Now().Add(-2*time.Hour), time.Hour, time.Now)
	if len(s.Errors) != 2 || s.Empty() {
		t.Errorf("sweep %+v; want both failed lookups recorded", s)
	}
}

// slowPullRuntime takes ten minutes of the fake clock to pull.
type slowPullRuntime struct {
	soakRuntime
	pulledAt []time.Time
}

func (r *slowPullRuntime) Pull(_ context.Context, spec RunSpec) RunSpec {
	r.clock.t = r.clock.t.Add(10 * time.Minute)
	r.pulledAt = append(r.pulledAt, r.clock.t)
	return spec
}

// startsJournal keeps every attempt it is told is starting.
type startsJournal struct{ starts []InFlight }

func (j *startsJournal) AttemptStarting(a InFlight) error { j.starts = append(j.starts, a); return nil }
func (j *startsJournal) AttemptRecorded(TestResult) error { return nil }
func (j *startsJournal) TestSettled(TestResult) error     { return nil }

// #1011: the pull happens before the attempt is recorded as in flight, so a
// slow pull does not eat into the window a resume waits for a create.
func TestASlowPullFinishesBeforeTheAttemptIsInFlight(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	rt := &slowPullRuntime{soakRuntime: soakRuntime{clock: clock}}
	j := &startsJournal{}
	if _, err := RunWithOptions(context.Background(), onePlan(soakTest(), 0), rt, Hooks{}, Options{Clock: clock.now, Journal: j}); err != nil {
		t.Fatal(err)
	}
	if len(j.starts) == 0 || len(j.starts) != len(rt.pulledAt) {
		t.Fatalf("%d attempt(s) started, %d pull(s); want one pull before each", len(j.starts), len(rt.pulledAt))
	}
	for i, a := range j.starts {
		if a.StartedAt.Before(rt.pulledAt[i]) {
			t.Errorf("attempt %d recorded as started at %s, before its pull finished at %s", i+1, a.StartedAt, rt.pulledAt[i])
		}
	}
}

// fakeExited is a runtime holding containers, running or exited, with their
// run and session-lock labels.
type fakeExited struct {
	exited  []ExitedContainer
	running map[string]bool
	removed []string
	listErr error
}

func (f *fakeExited) ListExited(context.Context) ([]ExitedContainer, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return slices.Clone(f.exited), nil
}

func (f *fakeExited) RemoveExited(_ context.Context, name string) error {
	if f.running[name] {
		return errors.New("container is running")
	}
	f.removed = append(f.removed, name)
	return nil
}

// #1147: exited containers whose session's lock is free are removed; those of
// a live session, those whose liveness cannot be told, and those with no lock
// label are left; each lock is probed once.
func TestSweepExitedRemovesOnlyContainersOfSessionsThatAreGone(t *testing.T) {
	f := &fakeExited{exited: []ExitedContainer{
		{Name: "dead-1", RunID: "r1", SessionLock: "/results/dead"},
		{Name: "dead-2", RunID: "r1", SessionLock: "/results/dead"},
		{Name: "live-1", RunID: "r2", SessionLock: "/results/live"},
		{Name: "unknown-1", RunID: "r3", SessionLock: "/results/gone"},
		{Name: "unlabelled", RunID: "r4"},
	}}
	probes := map[string]int{}
	live := func(lock string) (bool, error) {
		probes[lock]++
		switch lock {
		case "/results/live":
			return true, nil
		case "/results/gone":
			return false, errors.New("no such file or directory")
		}
		return false, nil
	}
	s := SweepExited(context.Background(), f, live, SweepLimit)
	if !slices.Equal(f.removed, []string{"dead-1", "dead-2"}) {
		t.Errorf("removed %q, want only the containers of the session that is gone", f.removed)
	}
	if len(s.Removed) != 2 || !strings.Contains(s.Removed[0], "dead-1 (run r1)") {
		t.Errorf("Removed = %q, want each removal named with its run", s.Removed)
	}
	if len(s.Errors) != 1 || !strings.Contains(s.Errors[0], "/results/gone") || s.More {
		t.Errorf("Errors = %q More = %v, want the failed probe alone", s.Errors, s.More)
	}
	for lock, n := range probes {
		if n != 1 {
			t.Errorf("%s probed %d times, want once", lock, n)
		}
	}
	if probes[""] != 0 {
		t.Error("a container with no lock label was probed")
	}
}

// The sweep is bounded: past the limit it stops and says more remain. A
// container the runtime refuses to remove (running again) is left and named.
func TestSweepExitedIsBoundedAndLeavesWhatTheRuntimeRefuses(t *testing.T) {
	f := &fakeExited{running: map[string]bool{"restarted": true}}
	f.exited = append(f.exited, ExitedContainer{Name: "restarted", RunID: "r", SessionLock: "/l"})
	for i := 0; i < 5; i++ {
		f.exited = append(f.exited, ExitedContainer{Name: "c" + string(rune('0'+i)), RunID: "r", SessionLock: "/l"})
	}
	s := SweepExited(context.Background(), f, func(string) (bool, error) { return false, nil }, 3)
	if len(f.removed) != 3 || !s.More {
		t.Errorf("removed %q More=%v, want three and more remaining", f.removed, s.More)
	}
	if len(s.Errors) != 1 || !strings.Contains(s.Errors[0], "running") {
		t.Errorf("Errors = %q, want the refused removal", s.Errors)
	}

	f = &fakeExited{listErr: errors.New("daemon down")}
	if s := SweepExited(context.Background(), f, nil, 3); len(s.Errors) != 1 || len(s.Removed) != 0 {
		t.Errorf("sweep with a failed listing = %+v, want only its error", s)
	}
}
