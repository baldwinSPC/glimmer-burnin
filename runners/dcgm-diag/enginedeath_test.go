// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build darwin || linux

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeTool(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// An engine killed at start names its signal at once, and so does a dcgmi that
// dies the same way (#1263).
func TestAnEngineThatDiedIsReportedAtOnceWithItsSignal(t *testing.T) {
	cfg := config{
		hostEngineBin: fakeTool(t, "kill -FPE $$"),
		dcgmiBin:      fakeTool(t, "kill -SEGV $$"),
		address:       "127.0.0.1:5555",
		engineTimeout: 30 * time.Second,
	}
	stop, died, err := startHostEngine(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	start := time.Now()
	_, err = waitForEngine(context.Background(), cfg, died)
	if err == nil || !strings.Contains(err.Error(), "floating point exception") || !strings.Contains(err.Error(), "segmentation fault") {
		t.Errorf("err = %v, want both signals named", err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("took %s to report an engine that was already dead", took)
	}
}

// An engine that goes to the background exits 0 and is still waited for.
func TestAnEngineThatWentToTheBackgroundIsWaitedFor(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	cfg := config{
		hostEngineBin: fakeTool(t, "(sleep 1; : > "+ready+") >/dev/null 2>&1 &"),
		dcgmiBin:      fakeTool(t, "[ -f "+ready+" ] && echo '2 GPUs found.'"),
		address:       "127.0.0.1:5555",
		engineTimeout: 30 * time.Second,
	}
	stop, died, err := startHostEngine(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if n, err := waitForEngine(context.Background(), cfg, died); err != nil || n != 2 {
		t.Errorf("waitForEngine = %d, %v; want 2 GPUs", n, err)
	}
}
