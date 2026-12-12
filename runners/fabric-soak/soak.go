// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// The accumulator, and what a fabric soak is actually for.
//
// ib-write-bw answers "does this link work right now". It runs for about a
// minute and reports an average, and it passes on a link with a marginal optic,
// a cable that is seated badly, or a transceiver that fails once it is warm.
// Those are the failures that hurt most in production, because they present as
// a slow training job or an occasional NCCL timeout rather than as a link that
// is down — and they are found by running the fabric for hours.
//
// So the figure that matters here is NOT the peak, and not even the mean. It is
// the WORST window and the SPREAD: a soak that averaged fine and spent ninety
// seconds at a third of line rate has found something, and an average hides it
// completely.

// window is one iteration's measurement.
type window struct {
	// slot is which rail pair and direction the window ran on — an index into
	// the rotation's slots (rotation.go). 0 on a soak with one slot.
	slot int
	gbps float64
	// ok is false for an iteration that failed or timed out. A failed window
	// contributes to the failure count and to NOTHING else — averaging a zero
	// into the bandwidth would report a fabric slower than it is, and a
	// fabricated zero is exactly what this project forbids elsewhere.
	ok bool
}

// soak accumulates windows over the run.
type soak struct {
	windows []window

	// connectRetries and connectFailures count the CONTROL-CONNECTION race,
	// which is not a property of the fabric and is deliberately kept out of
	// windows[] so it can never reach failures() and indict a link.
	//
	// perftest's listener exits when its sender disconnects — that is the
	// normal end of every window — and a fresh one is started for the next
	// window. Until it has bound its control port, a sender that starts in the
	// gap is refused (#496: 19 refusals in 359 windows, with the link moving
	// data at 97.50 Gb/s either side of every one of them and every port
	// counter delta zero). A refusal happens BEFORE any traffic, so it is
	// evidence about this runner's own restart timing and about nothing else.
	// So is a window one end could not set up over the control channel
	// (errWindowSetup), which is counted here too.
	connectRetries  int
	connectFailures int

	// log is the per-window series and event log (#755, devlog.go): each
	// window's bandwidth in a UTC-timed bucket, each failed or refused window
	// as an event. Evidence only; nothing above reads it.
	log devLog

	// fabric is the per-window fabric counter series (#948, fabricseries.go).
	// nil records nothing, which is what the window tests use.
	fabric *fabricWindowLog
}

// recordConnectRetry counts one refused attempt that a later attempt recovered.
func (s *soak) recordConnectRetries(n int) { s.connectRetries += n }

// recordConnectFailure counts a window whose retries were all refused.
//
// It deliberately does NOT append to windows[]: a window that never opened its
// control connection did not soak the link, so counting it as a failed window
// would report "the link carried traffic and stopped carrying it" about a
// window in which no traffic was ever attempted. Where EVERY window is refused,
// windows[] stays empty and runClient's existing "no window completed" path
// reports Error — unjudged — which is the correct verdict for a link nobody
// measured.
func (s *soak) recordConnectFailure() {
	s.connectFailures++
	s.log.event(0, time.Now(), "connect_refused", "a window never opened its control connection")
}

func (s *soak) record(gbps float64, ok bool) { s.recordAt(0, gbps, ok) }

// recordAt records one window on a given slot of the rotation.
func (s *soak) recordAt(slot int, gbps float64, ok bool) {
	s.windows = append(s.windows, window{slot: slot, gbps: gbps, ok: ok})
	if ok {
		s.log.sample(0, time.Now(), map[string]float64{"gbps": gbps})
	} else {
		s.log.event(0, time.Now(), "window_failed", fmt.Sprintf("window %d failed or was unreadable", len(s.windows)))
	}
}

// attemptsIn is how many windows ran on a slot, good or not. Zero means the
// rail and direction it names were never exercised at all.
func (s *soak) attemptsIn(slot int) int {
	n := 0
	for _, w := range s.windows {
		if w.slot == slot {
			n++
		}
	}
	return n
}

// minWhere is the worst completed window among the slots in, and false when
// none of them completed one: a slot with no measurement has no minimum, and
// reporting zero for it would be a bandwidth nobody measured.
func (s *soak) minWhere(in func(slot int) bool) (float64, bool) {
	var lo float64
	found := false
	for _, w := range s.windows {
		if !w.ok || !in(w.slot) {
			continue
		}
		if !found || w.gbps < lo {
			lo, found = w.gbps, true
		}
	}
	return lo, found
}

// devlogArtifact is the fenced devlog.ndjson, with the port-counter deltas
// the final reading found added as events. Rendered once, at the end.
func (s *soak) devlogArtifact(c *counterReport) string {
	if c != nil && c.read && c.clean {
		rails := make([]string, 0, len(c.rails))
		for rail := range c.rails {
			rails = append(rails, rail)
		}
		sort.Strings(rails)
		for _, rail := range rails {
			d := c.rails[rail]
			names := make([]string, 0, len(d))
			for name := range d {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				if v := d[name]; v != 0 {
					s.log.event(0, time.Now(), "port_counter", fmt.Sprintf("%s on %s rose by %d over the soak", name, rail, v))
				}
			}
		}
	}
	if s.log.empty() {
		return ""
	}
	return s.log.render(devlogBudget)
}

// iterations is every window attempted, good or not.
func (s *soak) iterations() int { return len(s.windows) }

// failures is the count of windows that did not complete.
//
// The metric this feeds is a COUNTER, so a healthy soak reports exactly zero
// and `Equal 0` is a safe gate from day one — unlike the bandwidth figures,
// which need a measured baseline first.
func (s *soak) failures() int {
	n := 0
	for _, w := range s.windows {
		if !w.ok {
			n++
		}
	}
	return n
}

// measured returns the bandwidths of the windows that completed.
func (s *soak) measured() []float64 {
	out := make([]float64, 0, len(s.windows))
	for _, w := range s.windows {
		if w.ok {
			out = append(out, w.gbps)
		}
	}
	return out
}

// stats is what the run reports about the completed windows.
type stats struct {
	count int
	min   float64
	max   float64
	mean  float64
	// stddev is the population standard deviation, in Gb/s.
	//
	// Reported alongside the minimum rather than instead of it: a link that
	// flaps produces a low minimum AND a wide spread, while a link that is
	// simply slow produces a low minimum and a narrow one. Distinguishing those
	// is the difference between replacing an optic and re-checking a cable
	// budget.
	stddev float64
	// p1 is the 1st percentile, nearest-rank — a value a window actually
	// reached. On a long soak it is a better floor than the single minimum,
	// which one scheduling hiccup can drag down.
	p1 float64
	// driftPct is the signed split-half drift of the completed windows in
	// time order: 100·(mean of the second half − mean of the first)/max, the
	// middle window of an odd count in neither (#547). Negative is a link
	// that got slower as it warmed — the optic or transceiver this soak exists
	// to find — which a minimum and a spread cannot tell apart from a link
	// that was slow in one window at random. driftOK is false below four
	// windows.
	driftPct float64
	driftOK  bool
}

func (s *soak) stats() (stats, bool) {
	v := s.measured()
	if len(v) == 0 {
		return stats{}, false
	}

	out := stats{count: len(v), min: v[0], max: v[0]}
	var total float64
	for _, x := range v {
		total += x
		if x < out.min {
			out.min = x
		}
		if x > out.max {
			out.max = x
		}
	}
	out.mean = total / float64(len(v))

	var sq float64
	for _, x := range v {
		d := x - out.mean
		sq += d * d
	}
	out.stddev = math.Sqrt(sq / float64(len(v)))

	sorted := append([]float64(nil), v...)
	sort.Float64s(sorted)
	rank := int(math.Ceil(0.01 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	out.p1 = sorted[rank-1]

	if k := len(v); k >= 4 {
		h := k / 2
		var a, b float64
		for _, x := range v[:h] {
			a += x
		}
		for _, x := range v[k-h:] {
			b += x
		}
		a /= float64(h)
		b /= float64(h)
		den := math.Max(math.Max(math.Abs(a), math.Abs(b)), 1e-9)
		out.driftPct = 100 * (b - a) / den
		out.driftOK = true
	}

	return out, true
}
