package localrun

import (
	"context"
	"errors"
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
