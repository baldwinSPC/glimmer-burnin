// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// InfiniBand/RoCE port error counters, read as a DELTA over the soak window.
//
// The delta is the whole point. These counters are lifetime totals for the
// port: a NIC that has been up for two hundred days will show a non-zero
// symbol_error that says nothing about the last four hours. Reporting
// the raw value would make every long-lived node look faulty and every freshly
// booted one look clean, which is the opposite of a measurement.
//
// A counter that moved DURING the run is evidence about this run. That is what
// makes `linkErrorEvents Equal 0` a gate worth writing, and it is why the
// baseline is taken before the first iteration rather than at process start.

// countersOfInterest are the port counters worth differencing, and why.
//
// Deliberately a short list. Every one of these moves on a link that is
// physically marginal — a bad optic, a loose seat, a transceiver failing at
// temperature — which is what a soak is looking for. Counters that move for
// ordinary congestion are excluded: they would fire on a healthy fabric under
// load and teach an operator to ignore the metric.
var countersOfInterest = []string{
	"symbol_error",        // physical-layer symbol errors
	"link_error_recovery", // the link renegotiated after an error
	"link_downed",         // the link dropped entirely
	"port_rcv_errors",     // malformed or damaged packets received
	"local_link_integrity_errors",
	"excessive_buffer_overrun_errors",
}

// The names are the kernel's sysfs file names under
// /sys/class/infiniband/<dev>/ports/<n>/counters, which are NOT the names
// perfquery prints: the file is `symbol_error` where perfquery says
// SymbolErrorCounter. This list once said `symbol_error_counter`, a file that
// does not exist, so every soak skipped the physical-layer signal it exists to
// find and still reported linkErrorEvents=0.

// portCounters is one port's readings, keyed by counter name.
type portCounters map[string]int64

// readPortCounters reads the counters for one device/port under a sysfs root.
//
// A counter that cannot be read is OMITTED rather than recorded as zero. That
// distinction carries all the way to the verdict: a zero delta says "this
// counter did not move", while an absence says "this counter was never read",
// and only the first is evidence a link is healthy. Reporting an unread counter
// as zero is how a fabric gets certified by a file nobody opened.
func readPortCounters(sysfsRoot, device, port string) portCounters {
	out, _ := readPortCountersWithReasons(sysfsRoot, device, port)
	return out
}

// readPortCountersWithReasons is readPortCounters plus, for every counter of
// interest that was NOT read, the reason it was not. An omission is still an
// omission, never a zero; this only stops it being a silent one, so a counter
// name that does not exist on the host shows up in the log instead of making
// linkErrorEvents quietly narrower than it claims to be.
func readPortCountersWithReasons(sysfsRoot, device, port string) (portCounters, map[string]string) {
	dir := filepath.Join(sysfsRoot, "class", "infiniband", device, "ports", port, "counters")
	out := portCounters{}
	unread := map[string]string{}
	for _, name := range countersOfInterest {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			unread[name] = err.Error()
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			unread[name] = "not an integer: " + err.Error()
			continue
		}
		// A counter pinned at its width's ceiling is not a measurement: the IB
		// PMA counters saturate rather than wrap, so a port that has been
		// erroring for a month reads the same before and after the soak and a
		// delta of zero would certify it. See fabricCounters (ibcounters.go).
		if c := ibCeiling("counters", name); c > 0 && v >= c {
			unread[name] = "saturated at its " + strconv.FormatInt(c, 10) + " ceiling, so a delta cannot be measured"
			continue
		}
		out[name] = v
	}
	return out, unread
}

// logUnread names each counter that was not read, in a stable order.
func logUnread(when string, unread map[string]string) {
	for _, name := range countersOfInterest {
		if reason, ok := unread[name]; ok {
			logf("fabric-soak: %s counter %s not read, so it is not in linkErrorEvents: %s", when, name, reason)
		}
	}
}

// delta subtracts a baseline from a final reading.
//
// Only counters present in BOTH are differenced. One that appeared or vanished
// mid-run was not measured across the window, and a delta computed against a
// missing endpoint would be the raw lifetime value wearing a delta's name.
//
// A NEGATIVE delta means the counter was reset — a port bounce, or a driver
// reload — which is not "minus four errors". It is reported as unmeasurable
// rather than clamped to zero, because clamping would silently turn a link that
// bounced mid-soak into a clean run.
func delta(before, after portCounters) (portCounters, bool) {
	out := portCounters{}
	reset := false
	for name, start := range before {
		end, ok := after[name]
		if !ok {
			continue
		}
		if end < start {
			reset = true
			continue
		}
		out[name] = end - start
	}
	return out, !reset
}

// total sums a delta into the single number a gate is written against.
//
// One counter would be more precise; one NUMBER is what a threshold can hold,
// and the individual deltas are emitted alongside as evidence so the precise
// answer is still in the result. A fabric where any of these moved is a fabric
// worth looking at, which makes the sum the right shape for the gate.
func (c portCounters) total() int64 {
	var n int64
	for _, v := range c {
		n += v
	}
	return n
}

// railKey names one port for the per-rail maps: "<device>/<port>".
func railKey(p rdmaPort) string { return p.Device + "/" + strconv.Itoa(p.Port) }

// railCounters is every rail's readings, keyed by railKey.
type railCounters map[string]portCounters

// readRailCounters reads the counters of EVERY ACTIVE port on this node, not
// only the one the soak's traffic uses.
//
// A rail that is not carrying the soak can still flap, and a node with a
// bouncing second rail is not a node to accept just because the rail under test
// stayed quiet. A port that is not ACTIVE at the baseline is skipped: its
// counters describe a link that was not up, and one that comes up mid-soak has
// no starting point to difference against.
func readRailCounters(sysfsRoot string, ports []rdmaPort) railCounters {
	out, _ := readRailCountersWithReasons(sysfsRoot, ports)
	return out
}

// readRailCountersWithReasons is readRailCounters plus, for every ACTIVE rail,
// each counter of interest that was not read and why — including a rail that
// yielded no counter at all, which readRailCounters leaves out of its map. An
// omission is still never a zero; this is what lets the caller withhold a sum
// that covers fewer counters than linkErrorEvents claims.
func readRailCountersWithReasons(sysfsRoot string, ports []rdmaPort) (railCounters, map[string]map[string]string) {
	out := railCounters{}
	unread := map[string]map[string]string{}
	for _, p := range ports {
		if p.State != "" && !strings.Contains(strings.ToUpper(p.State), "ACTIVE") {
			continue
		}
		c, why := readPortCountersWithReasons(sysfsRoot, p.Device, strconv.Itoa(p.Port))
		if len(why) > 0 {
			unread[railKey(p)] = why
		}
		if len(c) == 0 {
			continue
		}
		out[railKey(p)] = c
	}
	return out, unread
}

// logRailUnread logs every rail's unread counters, in a stable order.
func logRailUnread(when string, unread map[string]map[string]string) {
	rails := make([]string, 0, len(unread))
	for rail := range unread {
		rails = append(rails, rail)
	}
	sort.Strings(rails)
	for _, rail := range rails {
		logUnread(when+" "+rail, unread[rail])
	}
}

// usableCounters is how many counters of interest were read on EVERY active
// rail at BOTH ends: a counter missing anywhere is not in the count.
func usableCounters(before, after map[string]map[string]string) int {
	missing := map[string]bool{}
	for _, side := range []map[string]map[string]string{before, after} {
		for _, why := range side {
			for name := range why {
				missing[name] = true
			}
		}
	}
	return len(countersOfInterest) - len(missing)
}

// counterCoverage is usableCounters for readings that arrive without reasons
// (the server end's, over the control channel): how many counters of interest
// every rail read at the baseline also carries at both ends. Zero when no rail
// was read.
func counterCoverage(before, after railCounters) int {
	if len(before) == 0 {
		return 0
	}
	n := 0
	for _, name := range countersOfInterest {
		everywhere := true
		for rail, b := range before {
			if _, ok := b[name]; !ok {
				everywhere = false
				break
			}
			if _, ok := after[rail][name]; !ok {
				everywhere = false
				break
			}
		}
		if everywhere {
			n++
		}
	}
	return n
}

// railDelta differences every rail that was readable at the baseline.
//
// clean is false when ANY rail's counter went backwards or a rail that had
// counters at the baseline has none now (the port vanished): either way there
// is no honest delta for that rail over the window. read is false when no rail
// yielded a single counter, which is "nothing was looked at" and never a zero.
func railDelta(before, after railCounters) (perRail railCounters, clean, read bool) {
	perRail = railCounters{}
	clean = true
	for rail, b := range before {
		if len(b) == 0 {
			continue
		}
		read = true
		a := after[rail]
		if len(a) == 0 {
			clean = false
			continue
		}
		d, ok := delta(b, a)
		if !ok {
			clean = false
		}
		perRail[rail] = d
	}
	return perRail, clean, read
}

// total sums every rail's delta.
func (r railCounters) total() int64 {
	var n int64
	for _, c := range r {
		n += c.total()
	}
	return n
}
