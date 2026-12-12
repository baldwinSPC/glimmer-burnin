// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// #607: each attempt's streams are kept, owner-only, and a second write of the
// same attempt (a resumed session) adds to the record rather than replacing it.
func TestRawAttemptOutputIsPrivateAndKeepsEveryAttempt(t *testing.T) {
	dir := t.TempDir()
	for _, attempt := range []int32{1, 2, 2} {
		if err := writeRawExecution(dir, "gemm", attempt, localrun.Execution{Stdout: "out\n", Stderr: "err\n"}); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{
		"attempt-1.stdout": "out\n", "attempt-1.stderr": "err\n",
		"attempt-2.stdout": "out\nout\n", "attempt-2.stderr": "err\nerr\n",
	} {
		p := filepath.Join(dir, "raw", "gemm", name)
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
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
	if err := writeRawExecution(dir, "../escape", 1, localrun.Execution{}); err == nil {
		t.Error("a test name that is not a path element was accepted")
	}
}
