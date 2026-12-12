// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

// stubBlock replaces blockForever for one test and reports whether it was
// reached. Both tests run debugNeverExit on the test goroutine: an earlier
// version blocked it for real in a goroutine that outlived the test, and that
// goroutine's metric() write raced the next test's os.Stdout swap (#983).
func stubBlock(t *testing.T) *bool {
	t.Helper()
	reached := false
	prev := blockForever
	blockForever = func() { reached = true }
	t.Cleanup(func() { blockForever = prev })
	return &reached
}

// TestDebugNeverExit_UnsetReturnsImmediately guards the default, unset case:
// this must be a true no-op on every ordinary run, since it sits directly in
// the server's normal return path.
func TestDebugNeverExit_UnsetReturnsImmediately(t *testing.T) {
	t.Setenv("FABRIC_SOAK_DEBUG_NEVER_EXIT", "")
	reached := stubBlock(t)
	out := captureStdout(t, func() { debugNeverExit(0) })
	if *reached {
		t.Fatal("debugNeverExit blocked with FABRIC_SOAK_DEBUG_NEVER_EXIT unset")
	}
	if out != "" {
		t.Errorf("debugNeverExit printed %q with FABRIC_SOAK_DEBUG_NEVER_EXIT unset, want nothing", out)
	}
}

// TestDebugNeverExit_SetBlocksForever is the regression test for #498: this
// is the whole point of the function, so "does it actually block" is the one
// thing worth asserting about it — and that the marker reaches the stored
// metrics BEFORE it blocks, or a run that carried the knob into a fleet would
// hang without saying why.
func TestDebugNeverExit_SetBlocksForever(t *testing.T) {
	t.Setenv("FABRIC_SOAK_DEBUG_NEVER_EXIT", "1")
	reached := stubBlock(t)
	out := captureStdout(t, func() { debugNeverExit(0) })
	if !*reached {
		t.Fatal("debugNeverExit returned without blocking with FABRIC_SOAK_DEBUG_NEVER_EXIT set — it must block forever")
	}
	if !strings.Contains(out, "debugNeverExit=true\n") {
		t.Errorf("stdout = %q, want the debugNeverExit=true marker emitted before blocking", out)
	}
}
