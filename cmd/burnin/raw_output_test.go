package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

func TestRawAttemptOutputIsPrivateAndKeepsEveryAttempt(t *testing.T) {
	dir := t.TempDir()
	raw, err := openRawRun(dir, "run-a")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	for attempt := int32(1); attempt <= 2; attempt++ {
		if err := writeRawExecution(raw, 1, attempt, localrun.Execution{Stdout: "stdout", Stderr: "stderr"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{
		"test-001-attempt-1.stdout", "test-001-attempt-1.stderr",
		"test-001-attempt-2.stdout", "test-001-attempt-2.stderr",
	} {
		p := filepath.Join(dir, "raw", "run-a", name)
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Ext(name)[1:]
		if string(data) != want {
			t.Errorf("%s = %q, want %q", name, data, want)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s permissions = %o, want 600", name, info.Mode().Perm())
		}
	}
	if dup, err := openRawRun(dir, "run-a"); !errors.Is(err, os.ErrExist) {
		if dup != nil {
			dup.Close()
		}
		t.Errorf("opening the same run twice = %v, want a conflict", err)
	}
}
