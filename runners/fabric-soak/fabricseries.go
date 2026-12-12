// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"time"
)

// The fabric counters as a PER-WINDOW series (#948).
//
// The run-level delta (linkErrorEvents, fabricErrorDelta) says whether a
// counter moved during a four-hour soak; it cannot say WHEN. A symbol error
// that starts at hour three, a pause storm that comes and goes, an optic whose
// temperature climbs and whose receive power sags as it warms — each is a
// shape over time, and only a reading after every window shows it. So the
// shared reader (zz_fabriccounters.go) is read after each window, differenced
// against the previous reading, and kept as fabric-counters.jsonl: one line per
// port per window, absent figures omitted rather than zeroed, thinned evenly
// when a long soak outgrows the budget. It is evidence beside the verdict,
// never part of it: pkg/runner lifts the fenced artifact out before the metric
// scanner sees it.

// fabricWindowLog is the series and the reading each window is differenced
// against. A nil log records nothing.
type fabricWindowLog struct {
	sysfs  string
	ports  []FabricPort
	et     FabricEthtool
	start  time.Time
	prev   FabricReading
	n      int
	series FabricSeries
}

func newFabricWindowLog(sysfs string, ports []FabricPort, et FabricEthtool) *fabricWindowLog {
	now := time.Now()
	return &fabricWindowLog{sysfs: sysfs, ports: ports, et: et, start: now, prev: ReadFabric(sysfs, ports, et, now)}
}

// window reads the counters at the end of one window.
func (l *fabricWindowLog) window() {
	if l == nil || len(l.ports) == 0 {
		return
	}
	cur := ReadFabric(l.sysfs, l.ports, l.et, time.Now())
	l.series.Add(FabricSeriesPoints(l.n, cur.At.Sub(l.start).Seconds(), DiffFabric(l.prev, cur)))
	l.prev = cur
	l.n++
}

// artifact is the fenced fabric-counters.jsonl, or "" with no window.
func (l *fabricWindowLog) artifact() string {
	if l == nil {
		return ""
	}
	return l.series.Artifact()
}

// fabricActivePorts is every ACTIVE rail, the set railCounters reads too: a
// rail that is not carrying the soak can still flap.
func fabricActivePorts(ports []rdmaPort) []FabricPort {
	var out []FabricPort
	for _, p := range ports {
		if p.State != "" && !strings.Contains(strings.ToUpper(p.State), "ACTIVE") {
			continue
		}
		out = append(out, FabricPort{Device: p.Device, Port: p.Port, Netdev: p.NetDev})
	}
	return out
}
