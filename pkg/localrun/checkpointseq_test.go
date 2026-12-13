package localrun

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Two stage members that checkpoint in the same instant derive the same
// window index. The receiver keys on it, so each must leave with its own.
func TestCheckpointSequence_ConcurrentMembersInOneInstantAreUniqueAndIncreasing(t *testing.T) {
	var mu sync.Mutex
	var got []Checkpoint
	h := lockedHooks(sequenceCheckpoints(Hooks{OnCheckpoint: func(c Checkpoint) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, c)
	}}, 0, nil))

	const members = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < members; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			h.checkpoint(Checkpoint{Test: "m", Sequence: 7})
		}()
	}
	close(start)
	wg.Wait()

	if len(got) != members {
		t.Fatalf("got %d checkpoints, want %d", len(got), members)
	}
	for i, c := range got {
		if i > 0 && c.Sequence <= got[i-1].Sequence {
			t.Errorf("sequence %d after %d: not strictly increasing", c.Sequence, got[i-1].Sequence)
		}
	}
	if got[0].Sequence != 7 {
		t.Errorf("first = %d, want the derived 7 kept when nothing collides", got[0].Sequence)
	}
	// A later window still leads: the derived value wins when it is ahead.
	h.checkpoint(Checkpoint{Test: "m", Sequence: 100})
	if last := got[len(got)-1].Sequence; last != 100 {
		t.Errorf("last = %d, want 100", last)
	}
}

type seqJournal struct {
	seqs []int
}

func (*seqJournal) AttemptStarting(InFlight) error   { return nil }
func (*seqJournal) AttemptRecorded(TestResult) error { return nil }
func (*seqJournal) TestSettled(TestResult) error     { return nil }

func (s *seqJournal) CheckpointSequenced(n int) error { s.seqs = append(s.seqs, n); return nil }

// A resume continues the numbering above what the earlier session emitted,
// even though the wall clock derives a smaller window.
func TestCheckpointSequence_ResumeContinuesAboveTheJournalsLastValue(t *testing.T) {
	spec := checkpointed(testSpec(), 1)
	rt := &streamingFake{
		fakeRuntime: fakeRuntime{steps: []Execution{exits(0, "bandwidthGbps=97.2\n")}},
		chunks:      []string{"bandwidthGbps=1\n", "bandwidthGbps=2\n", "bandwidthGbps=3\n"},
	}
	p := onePlan(PlannedTest{Name: "t", Spec: spec, Required: true}, 0)
	var seen []Checkpoint
	j := &seqJournal{}
	clock := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	_, err := runPlan(context.Background(), p, rt, Hooks{
		OnCheckpoint: func(c Checkpoint) { seen = append(seen, c) },
	}, func() time.Time { clock = clock.Add(time.Second); return clock },
		Options{Journal: j, Resume: &Resume{CheckpointSequence: 500}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(seen) < 2 {
		t.Fatalf("got %d checkpoints, want at least 2", len(seen))
	}
	for i, c := range seen {
		if want := 501 + i; c.Sequence != want {
			t.Errorf("checkpoint %d sequence = %d, want %d", i, c.Sequence, want)
		}
	}
	if len(j.seqs) != len(seen) || j.seqs[len(j.seqs)-1] != seen[len(seen)-1].Sequence {
		t.Errorf("journalled %v, want every emitted sequence ending at %d", j.seqs, seen[len(seen)-1].Sequence)
	}
}
