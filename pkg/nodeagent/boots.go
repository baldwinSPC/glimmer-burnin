package nodeagent

import (
	"fmt"
	"time"
)

// The boot record: a hard-locked node as run evidence (#647).
//
// A node that hard-locks mid-test takes its runner, its window and the agent
// down with it, so nothing reports the lock-up while it happens. What
// survives is the agent's persisted snapshot: it has no clean stop, and the
// next boot has another boot id. The agent turns each such pair into an
// UncleanStop and keeps them, bounded, in a history it carries from boot to
// boot through the same state file.
//
// A test window opened with the run's start time then reports
// UncleanStopsMetric: how many unclean stops ended a boot of this node since
// the run began. A profile gates it like any node* metric (`Equal 0`), so a
// node that crashed during its burn-in cannot pass the tests run after it
// came back.
//
// # Fail closed
//
// The count is only reported when the record provably covers the whole run.
// It is OMITTED, never zero, when the kernel's boot id is unreadable (reboots
// cannot be told apart), when the record began after the run started (a new
// install, or a state file that was lost or did not parse), when the history
// overflowed past the run's start, or when the window was opened without a
// run start. A gate on it then fails closed, as for any missing metric.
//
// The record assumes the agent runs on every boot, as both shipped installs
// do. A boot the agent never saw, or an agent stopped by hand before the host
// went down, is not a gap it can detect.

// UncleanStopsMetric is the node* contract metric a window reports from the
// boot record.
const UncleanStopsMetric = "nodeUncleanStops"

// maxUncleanStops bounds the history. Past it the oldest stop is dropped and
// the record is whole only from that stop's NextBoot.
const maxUncleanStops = 16

// BootHistory is the agent's record of this host's unclean stops.
type BootHistory struct {
	// Since is when the record became whole: every unclean stop whose next
	// boot began after it is in UncleanStops. Zero when there is no record.
	Since time.Time `json:"since,omitzero"`
	// Unavailable says why there is no record. Set, it means no count can
	// be given, not that the host never crashed.
	Unavailable  string        `json:"unavailable,omitempty"`
	UncleanStops []UncleanStop `json:"uncleanStops,omitempty"`
}

// UncleanStop is one boot that ended without the agent's clean stop: a
// crash, a power cut or a hard lock.
type UncleanStop struct {
	BootID string `json:"bootID,omitempty"`
	// LastHeartbeat is the last sample persisted during that boot.
	LastHeartbeat time.Time `json:"lastHeartbeat"`
	// NextBoot is when the following boot began (the kernel's btime, or the
	// agent's own start when that is unreadable). The stop happened between
	// LastHeartbeat and NextBoot.
	NextBoot time.Time `json:"nextBoot"`
}

func (h BootHistory) clone() BootHistory {
	h.UncleanStops = append([]UncleanStop(nil), h.UncleanStops...)
	return h
}

// nextHistory is the record for this boot, from what the last agent persisted.
//
//   - No boot id now: no record. Reboots cannot be told apart.
//   - Nothing persisted, or a snapshot with no boot id or no record of its
//     own (one written before the record existed): a new record, whole from
//     this agent's start.
//   - The same boot (the agent restarted): the record carries over. No
//     reboot can hide inside one boot.
//   - Another boot: the record carries over, plus that boot's stop when it
//     was not clean.
func nextHistory(prev *Snapshot, current string, booted, started time.Time) BootHistory {
	if current == "" {
		return BootHistory{Unavailable: "the kernel's boot id is unreadable, so a reboot cannot be told from an agent restart"}
	}
	if prev == nil || prev.Heartbeat.BootID == "" || prev.Boots.Since.IsZero() {
		return BootHistory{Since: started}
	}
	h := prev.Boots.clone()
	if prev.Heartbeat.BootID == current || prev.Heartbeat.CleanStop {
		return h
	}
	last := prev.Heartbeat.SampledAt
	if last.IsZero() {
		last = prev.Heartbeat.AgentStarted
	}
	next := booted
	if next.IsZero() {
		next = started
	}
	h.UncleanStops = append(h.UncleanStops, UncleanStop{BootID: prev.Heartbeat.BootID, LastHeartbeat: last, NextBoot: next})
	for len(h.UncleanStops) > maxUncleanStops {
		// What is dropped can no longer be counted, so the record is whole
		// only after it.
		h.Since = h.UncleanStops[0].NextBoot
		h.UncleanStops = h.UncleanStops[1:]
	}
	return h
}

// UncleanStopsSince counts the unclean stops that may have happened at or
// after since. A stop counts when the boot after it began at or after since,
// which also counts a node that went down before since and came back after
// it: the record cannot place the stop more exactly, so it errs towards
// reporting. The second result is why no count can be given, and is empty
// when the first is one.
func (h BootHistory) UncleanStopsSince(since time.Time) (int, string) {
	switch {
	case h.Unavailable != "":
		return 0, h.Unavailable
	case since.IsZero():
		return 0, "the window was opened without the run's start time"
	case h.Since.IsZero():
		return 0, "the agent has no boot record"
	case h.Since.After(since):
		return 0, fmt.Sprintf("the agent's boot record begins at %s, after the run started at %s, so a stop before it could be missed",
			h.Since.UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339))
	}
	n := 0
	for _, s := range h.UncleanStops {
		if !s.NextBoot.Before(since) {
			n++
		}
	}
	return n, ""
}
