// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// Streaming the harness's output (#677).
//
// The harness used to be run to completion and its output echoed afterwards.
// That was harmless for a sweep that finishes in seconds and wrong for a soak
// that runs for hours: nothing reached the log while it ran, a pod killed at
// its deadline left no evidence of how far the soak had got, and the
// heartbeat watchdog had nothing to watch. So every line is echoed as it
// arrives, and each SNAPSHOT line nccl_pair prints during a soak becomes a
// progress snapshot on stdout: a heartbeatSeq, the figures so far, and — on
// the rank that reports the collective — the worst batch so far. pkg/runner
// is last-occurrence-wins, so a log cut at any point still parses into the
// soak as far as it went, and the final report overwrites every snapshot.

// lineWriter collects everything written to it and hands each complete line
// to onLine as it arrives. Safe for the two writers exec gives it (stdout and
// stderr share one).
type lineWriter struct {
	mu     sync.Mutex
	all    strings.Builder
	part   []byte
	onLine func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.all.Write(p)
	w.part = append(w.part, p...)
	for {
		i := bytes.IndexByte(w.part, '\n')
		if i < 0 {
			break
		}
		line := string(w.part[:i])
		w.part = w.part[i+1:]
		if w.onLine != nil {
			w.onLine(line)
		}
	}
	return len(p), nil
}

// flush hands a final unterminated line over.
func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.part) > 0 && w.onLine != nil {
		w.onLine(string(w.part))
	}
	w.part = nil
}

func (w *lineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.all.String()
}

// echoLine copies one harness line into the log, prefixed so that no line of
// it can be mistaken for a key=value metric by pkg/runner's parser. NCCL's own
// diagnostics travel this way too, which is the point: they are the first
// thing anyone wants when a collective is slow.
func echoLine(line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	fmt.Printf("| %s\n", sanitize(line))
}

// snapshot is one SNAPSHOT line from nccl_pair.
type snapshot struct {
	seq       int64
	elapsedS  float64
	batches   int64
	wrong     int64
	minBusGBs float64
}

// parseSnapshot reads "SNAPSHOT seq=N elapsed_s=S batches=N wrong=N
// min_busbw_gbs=B ...". ok is false for any other line, and for a SNAPSHOT
// line missing a field: a snapshot that cannot be read whole is not emitted
// in part.
func parseSnapshot(line string) (snapshot, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "SNAPSHOT ")
	if !ok {
		return snapshot{}, false
	}
	f := fields(rest)
	var s snapshot
	var errs [5]error
	s.seq, errs[0] = strconv.ParseInt(f["seq"], 10, 64)
	s.elapsedS, errs[1] = strconv.ParseFloat(f["elapsed_s"], 64)
	s.batches, errs[2] = strconv.ParseInt(f["batches"], 10, 64)
	s.wrong, errs[3] = strconv.ParseInt(f["wrong"], 10, 64)
	s.minBusGBs, errs[4] = strconv.ParseFloat(f["min_busbw_gbs"], 64)
	for _, err := range errs {
		if err != nil {
			return snapshot{}, false
		}
	}
	return s, true
}

// snapshotter echoes every harness line and turns each SNAPSHOT into a
// progress snapshot. reporting is true on the end whose figures are the
// collective's (the Pair client, Group rank 0, Node scope); every other rank
// prints only its own readings, for the reason runGroupRank gives.
type snapshotter struct {
	reporting bool
	hb        heartbeat
}

func newSnapshotter(reporting bool) *snapshotter { return &snapshotter{reporting: reporting} }

func (s *snapshotter) line(line string) {
	echoLine(line)
	snap, ok := parseSnapshot(line)
	if !ok {
		return
	}
	s.hb.beat()
	metric("elapsed_s", strconv.FormatFloat(snap.elapsedS, 'f', 2, 64))
	metric("iterations_completed", strconv.FormatInt(snap.batches, 10))
	metric("wrong_count", strconv.FormatInt(snap.wrong, 10))
	if s.reporting && snap.batches > 0 {
		metric("minBusBandwidthGBs", strconv.FormatFloat(snap.minBusGBs, 'f', 2, 64))
	}
}
