// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// railsFixture writes a sysfs tree with one counters directory per
// "device/port" key and returns its root.
func railsFixture(t *testing.T, rails map[string]map[string]int64) string {
	t.Helper()
	root := t.TempDir()
	for rail, values := range rails {
		dev, port := filepath.Split(rail)
		dir := filepath.Join(root, "class", "infiniband", filepath.Clean(dev), "ports", port, "counters")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, v := range values {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(strconv.FormatInt(v, 10)+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

var twoRails = []rdmaPort{
	{Device: "mlx5_0", Port: 1, State: "4: ACTIVE"},
	{Device: "mlx5_1", Port: 1, State: "4: ACTIVE"},
	{Device: "mlx5_2", Port: 1, State: "1: DOWN"},
}

func TestEveryActiveRailIsReadAndADownRailIsNot(t *testing.T) {
	root := railsFixture(t, map[string]map[string]int64{
		"mlx5_0/1": {"symbol_error_counter": 1},
		"mlx5_1/1": {"symbol_error_counter": 2},
		"mlx5_2/1": {"symbol_error_counter": 3},
	})
	got := readRailCounters(root, twoRails)
	if len(got) != 2 {
		t.Fatalf("read %d rails, want the 2 ACTIVE ones: %v", len(got), got)
	}
	if _, down := got["mlx5_2/1"]; down {
		t.Error("a DOWN port was read; it has no baseline to difference against")
	}
}

func TestAMovingCounterOnAnIdleRailReachesTheTotal(t *testing.T) {
	// The rail under test stayed quiet; the other one is flapping. The node is
	// not clean, and a total taken from the selected port alone would say so.
	before := readRailCounters(railsFixture(t, map[string]map[string]int64{
		"mlx5_0/1": {"link_downed": 0},
		"mlx5_1/1": {"link_downed": 2},
	}), twoRails)
	after := readRailCounters(railsFixture(t, map[string]map[string]int64{
		"mlx5_0/1": {"link_downed": 0},
		"mlx5_1/1": {"link_downed": 5},
	}), twoRails)

	perRail, clean, read := railDelta(before, after)
	if !read || !clean {
		t.Fatalf("read=%v clean=%v, want both true", read, clean)
	}
	if perRail.total() != 3 {
		t.Errorf("total = %d, want 3 from the second rail", perRail.total())
	}
	if perRail["mlx5_0/1"].total() != 0 {
		t.Errorf("the quiet rail reported %v", perRail["mlx5_0/1"])
	}
}

func TestACounterResetOnAnyRailMakesTheWholeDeltaUnclean(t *testing.T) {
	before := readRailCounters(railsFixture(t, map[string]map[string]int64{
		"mlx5_0/1": {"link_downed": 1},
		"mlx5_1/1": {"link_downed": 9},
	}), twoRails)
	after := readRailCounters(railsFixture(t, map[string]map[string]int64{
		"mlx5_0/1": {"link_downed": 1},
		"mlx5_1/1": {"link_downed": 0},
	}), twoRails)
	if _, clean, _ := railDelta(before, after); clean {
		t.Error("a reset on the second rail was treated as a valid delta")
	}
}

func TestARailThatVanishedMidSoakIsUncleanNotQuiet(t *testing.T) {
	before := readRailCounters(railsFixture(t, map[string]map[string]int64{
		"mlx5_0/1": {"link_downed": 1},
		"mlx5_1/1": {"link_downed": 1},
	}), twoRails)
	after := readRailCounters(railsFixture(t, map[string]map[string]int64{
		"mlx5_0/1": {"link_downed": 1},
	}), twoRails)
	if _, clean, _ := railDelta(before, after); clean {
		t.Error("a rail whose counters disappeared was reported as having moved nothing")
	}
}

func TestNothingReadIsNotAZero(t *testing.T) {
	empty := readRailCounters(filepath.Join(t.TempDir(), "nope"), twoRails)
	if _, _, read := railDelta(empty, empty); read {
		t.Error("an unreadable sysfs was reported as read")
	}
}

// captureStdout returns what fn printed to stdout, which is where metric lines go.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	fn()
	os.Stdout = old
	_ = w.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestServerEndCountersAreReportedAndNeverZeroedWhenUnreadable(t *testing.T) {
	b := railCounters{"mlx5_0/1": {"link_downed": 1}}
	moved := railCounters{"mlx5_0/1": {"link_downed": 4}}
	reset := railCounters{"mlx5_0/1": {"link_downed": 0}}

	report := func(before, after railCounters) counterReport {
		var c counterReport
		c.rails, c.clean, c.read = railDelta(before, after)
		return c
	}

	out := captureStdout(t, func() { emitServerCounters(report(b, moved)) })
	for _, want := range []string{"serverLinkErrorEvents=3", "serverFabricRailsRead=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if out := captureStdout(t, func() { emitServerCounters(report(b, reset)) }); !strings.Contains(out, "serverLinkErrorEvents=n/a") {
		t.Errorf("a reset was not n/a: %q", out)
	}
	if out := captureStdout(t, func() { emitServerCounters(report(railCounters{}, railCounters{})) }); !strings.Contains(out, "serverLinkErrorEvents=n/a") {
		t.Errorf("nothing read was not n/a: %q", out)
	}
	// A server the client could not ask is an unread end, never a zero.
	if out := captureStdout(t, func() { emitServerCounters(counterReport{}) }); !strings.Contains(out, "serverLinkErrorEvents=n/a") {
		t.Errorf("an unreachable server was not n/a: %q", out)
	}
}

func TestEmitReportsTheTotalAcrossRailsAndHowManyWereRead(t *testing.T) {
	c := &counterReport{
		rails: railCounters{"mlx5_0/1": {"link_downed": 0}, "mlx5_1/1": {"symbol_error_counter": 2}},
		clean: true, read: true,
	}
	out := captureStdout(t, func() { emit(&soak{}, nil, c, false) })
	for _, want := range []string{"linkErrorEvents=2", "fabricRailsRead=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
}
