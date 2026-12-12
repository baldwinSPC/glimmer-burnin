// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// devlogLines splits a rendered artifact into its NDJSON lines, failing the
// test if the fence or any line is malformed.
func devlogLines(t *testing.T, a string) []map[string]any {
	t.Helper()
	if !strings.HasPrefix(a, "-----BEGIN BURNIN ARTIFACT devlog.ndjson application/x-ndjson-----\n") ||
		!strings.HasSuffix(a, "-----END BURNIN ARTIFACT-----\n") {
		t.Fatalf("not fenced:\n%s", a)
	}
	body := strings.TrimSuffix(strings.SplitN(a, "\n", 2)[1], "-----END BURNIN ARTIFACT-----\n")
	var out []map[string]any
	for i, l := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("line %d is not JSON: %q: %v", i+1, l, err)
		}
		out = append(out, m)
	}
	return out
}

// The Go copy speaks the same schema as devlog.h, keeps an excursion through
// coarsening, and stays within budget for a long soak.
func TestDevlogGoCopyMatchesTheSchemaAndKeepsExtremes(t *testing.T) {
	var l devLog
	t0 := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 7*24*3600; i += 30 {
		v := 97.5
		if i == 3600 {
			v = 31.0 // one bad window an hour in
		}
		l.sample(0, t0.Add(time.Duration(i)*time.Second), map[string]float64{"gbps": v})
	}
	l.event(0, t0.Add(time.Hour), "window_failed", "window 120 failed \"quoted\" \xff")
	a := l.render(devlogBudget)
	if len(a) > devlogBudget {
		t.Fatalf("%d bytes, over the %d budget", len(a), devlogBudget)
	}
	lines := devlogLines(t, a)
	if lines[0]["schema"] != float64(1) || lines[0]["kind"] != "devlog" {
		t.Fatalf("header %v", lines[0])
	}
	minSeen, buckets, events := 1e9, 0, 0
	for _, m := range lines[1:] {
		switch m["type"] {
		case "bucket":
			buckets++
			g := m["gbps"].([]any)
			if v := g[0].(float64); v < minSeen {
				minSeen = v
			}
		case "event":
			events++
			if !strings.HasSuffix(m["t"].(string), "Z") {
				t.Errorf("event not in UTC: %v", m)
			}
		}
	}
	if minSeen != 31.0 {
		t.Errorf("the bad window's 31 Gb/s did not survive coarsening; min seen %v", minSeen)
	}
	if buckets == 0 || buckets > devlogMaxBuckets || events != 1 {
		t.Errorf("buckets=%d events=%d", buckets, events)
	}
	if !strings.Contains(a, `"t":"2026-12-11T00:00:00.000Z"`) {
		t.Error("the first bucket does not start at the start")
	}
}

// Events keep the first and last of the run and count the middle.
func TestDevlogGoCopyKeepsFirstAndLastEvents(t *testing.T) {
	var l devLog
	t0 := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 2000; i++ {
		l.event(0, t0.Add(time.Duration(i)*time.Second), "window_failed", "n")
	}
	l.event(0, t0.Add(time.Hour), "connect_refused", "last")
	a := l.render(devlogBudget)
	lines := devlogLines(t, a)
	if lines[0]["eventsDropped"].(float64) == 0 {
		t.Error("drops not reported")
	}
	if !strings.Contains(a, `"t":"2026-12-11T00:00:00.000Z","kind":"window_failed"`) ||
		!strings.Contains(a, `"kind":"connect_refused","detail":"last"`) {
		t.Error("the first or the last event was lost")
	}
}

// A soak's record leaves the runner with the final figures: each window's
// bandwidth, each failed window and any port-counter rise.
func TestSoakRendersItsDevlog(t *testing.T) {
	var s soak
	s.record(97.5, true)
	s.record(0, false)
	s.recordConnectFailure()
	a := s.devlogArtifact(&counterReport{read: true, clean: true, rails: railCounters{"mlx5_0/1": portCounters{"symbol_error": 3, "link_downed": 0}}})
	for _, want := range []string{`"gbps":[97.500,97.500,97.500]`, `"kind":"window_failed"`,
		`"kind":"connect_refused"`, `"detail":"symbol_error on mlx5_0/1 rose by 3 over the soak"`} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %s in\n%s", want, a)
		}
	}
	if strings.Contains(a, "link_downed") {
		t.Error("a counter that did not move was reported as an event")
	}
	devlogLines(t, a)
}

// writeDevlog prints a rendered block whole, and refuses anything that is not
// exactly one closed fence: an event detail carrying a newline must still
// arrive as one escaped JSON line, never as a line of its own.
func TestWriteDevlogPrintsOnlyOneClosedFence(t *testing.T) {
	var l devLog
	t0 := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	l.sample(0, t0, map[string]float64{"gbps": 97.5})
	l.event(0, t0, "window_failed", "line one\nfake_key=1\r\n")
	block := l.render(devlogBudget)

	var out strings.Builder
	writeDevlog(&out, block)
	if out.String() != block {
		t.Fatalf("a well-formed block was not printed whole:\n%s", out.String())
	}
	if strings.Contains(out.String(), "\nfake_key=1") {
		t.Fatalf("an event detail's newline reached stdout raw:\n%s", out.String())
	}
	for name, bad := range map[string]string{
		"unterminated": strings.TrimSuffix(block, devlogEnd),
		"doubled":      block + block,
		"unfenced":     "fake_key=1\n",
	} {
		var o strings.Builder
		writeDevlog(&o, bad)
		if o.Len() != 0 {
			t.Errorf("%s: printed %q", name, o.String())
		}
	}
}
