// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"io"
	"os"
	"testing"
	"time"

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

// The heartbeat is what the operator's watchdog reads from a running pod. It
// must print on the FIRST beat (so the watchdog arms as soon as the loop runs),
// stay quiet until its interval has passed, and advance a counter under the
// exact canonical name the operator watches.
func TestTheHeartbeatPrintsOnTheFirstBeatThenAtMostOncePerInterval(t *testing.T) {
	clock := time.Unix(1750000000, 0)
	hb := &heartbeat{every: time.Minute, now: func() time.Time { return clock }}

	out := captureStdout(t, func() {
		if !hb.beat() {
			t.Error("the first beat printed nothing; the watchdog could not arm until a minute in")
		}
		clock = clock.Add(30 * time.Second)
		if hb.beat() {
			t.Error("a beat inside the interval printed")
		}
		clock = clock.Add(31 * time.Second)
		if !hb.beat() {
			t.Error("a beat past the interval printed nothing")
		}
	})

	if out != "heartbeatSeq=1\nheartbeatSeq=2\n" {
		t.Fatalf("stdout = %q", out)
	}
	if got := runner.Parse("fabric-soak", out, 0).Metrics["heartbeatSeq"]; got != "2" {
		t.Errorf("the operator would read heartbeatSeq=%q, want 2 (last occurrence wins)", got)
	}
}

func TestANilHeartbeatIsSilent(t *testing.T) {
	var hb *heartbeat
	if out := captureStdout(t, func() { hb.beat() }); out != "" {
		t.Errorf("a nil heartbeat printed %q", out)
	}
}

func TestTheHeartbeatIntervalComesFromTheEnvironment(t *testing.T) {
	t.Setenv("BURNIN_HEARTBEAT_SECONDS", "15")
	if got := newHeartbeat().every; got != 15*time.Second {
		t.Errorf("every = %s, want 15s", got)
	}
}
