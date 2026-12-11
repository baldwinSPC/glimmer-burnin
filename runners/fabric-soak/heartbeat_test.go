// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"io"
	"os"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// captureStdout runs fn with os.Stdout redirected and returns what it printed.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = saved }()
	fn()
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// The heartbeat is what the watchdogs read from a running runner. Every beat
// advances one counter, under the exact canonical name they watch.
func TestEveryBeatAdvancesTheHeartbeat(t *testing.T) {
	var hb heartbeat
	out := captureStdout(t, func() {
		hb.beat()
		hb.beat()
	})
	if out != "heartbeatSeq=1\nheartbeatSeq=2\n" {
		t.Fatalf("stdout = %q", out)
	}
	if got := runner.Parse("fabric-soak", out, 0).Metrics["heartbeatSeq"]; got != "2" {
		t.Errorf("a watchdog would read heartbeatSeq=%q, want 2 (last occurrence wins)", got)
	}
}

func TestANilHeartbeatIsSilent(t *testing.T) {
	var hb *heartbeat
	if out := captureStdout(t, func() { hb.beat() }); out != "" {
		t.Errorf("a nil heartbeat printed %q", out)
	}
}
