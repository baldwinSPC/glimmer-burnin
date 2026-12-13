package main

import (
	"testing"
	"time"
)

// The last checkpoint sequence is journalled and handed to a resume, and a
// lower value never moves it back.
func TestJournalKeepsTheLastCheckpointSequenceForAResume(t *testing.T) {
	dir := t.TempDir()
	now := func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }
	j, err := newJournal(dir, journalState{RunUID: "u", StartedAt: now()}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{3, 9, 5} {
		if err := j.CheckpointSequenced(n); err != nil {
			t.Fatal(err)
		}
	}
	re, err := loadJournal(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := re.resumeState("cause", "01").CheckpointSequence; got != 9 {
		t.Errorf("resume CheckpointSequence = %d, want 9", got)
	}
}
