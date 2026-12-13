package verdict

import (
	"math"
	"strconv"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// IsWindowedCount reports whether a metric is a WINDOWED COUNT that acceptance
// may be decided on: registered, safe to threshold on, dimensionless, and
// summed across windows. The fault counters — miscompares, nonfiniteCount,
// xidEvents, kernelFatalErrors, pcieReplayErrors — are the ones that matter.
//
// Those four properties together are what make a partial reading meaningful.
// A count of events during a window can only grow as the window goes on, so a
// reading taken before the window was cut short is a LOWER BOUND on what the
// whole window would have reported. A lifetime total (Last), a floor or a
// ceiling has no such property, and an unregistered name has no declared
// meaning at all, so none of them qualifies.
//
// The class also holds counts nobody gates with a ceiling (iterationsCompleted,
// xidWindowsWatched). That is harmless: InterruptedFaults only ever reads a
// count under a ceiling, never under a floor.
func IsWindowedCount(name string) bool {
	m, ok := contract.Lookup(name)
	return ok &&
		m.SafeToThresholdOn() &&
		m.Unit == contract.UnitNone &&
		m.Aggregation == contract.AggSum
}

// WindowedCounts is the windowed counts (IsWindowedCount) among metrics, or nil
// when there are none.
func WindowedCounts(metrics map[string]string) map[string]string {
	var counts map[string]string
	for name, raw := range metrics {
		if IsWindowedCount(name) {
			if counts == nil {
				counts = make(map[string]string)
			}
			counts[name] = raw
		}
	}
	return counts
}

// InterruptedFaults returns the gates that the windowed counts of an
// INTERRUPTED execution already violate beyond retraction.
//
// An execution that ends in Error — a crash, a hang reaped at its deadline, an
// eviction — is retryable, because an Error says the hardware was not judged.
// That is false when the runner had already counted faults before it was
// ended: a miscompare or an Xid observed at minute ten is a fact about the
// part, and retrying until an attempt comes out clean would launder it into an
// acceptance. This is the rule that stops that.
//
// Only a windowed count (IsWindowedCount) is read, and only a gate it provably
// breaks counts: LessThanOrEqual, or Equal once the count has passed the value.
// Both hold for a lower bound, since more of the window could only have added
// to it. Every other gate is left to an execution that measures it in full:
// Equal on a count still short of its value, any floor, and anything on a
// metric the interrupted execution did not report (absence is not a fault
// here; it is an Error, which is what the execution already is). The result is
// nil when nothing is proven.
func InterruptedFaults(metrics map[string]string, thresholds []contract.Threshold) []Violation {
	counts := WindowedCounts(metrics)
	if len(counts) == 0 {
		return nil
	}
	var proven []Violation
	for _, v := range Evaluate(counts, nil, thresholds).Violations {
		if v.Cause != CauseMeasurement || v.Index < 0 || v.Index >= len(thresholds) {
			continue
		}
		th := thresholds[v.Index]
		if !IsWindowedCount(th.Metric) {
			continue
		}
		switch th.Comparison {
		case contract.LTE:
			proven = append(proven, v)
		case contract.EQ:
			// A Measurement violation means both numbers parsed, both are
			// finite, and they differ: over the value is proven, under it is
			// not, since the rest of the window could still have reached it.
			if exceeds(counts[th.Metric], th.Value) {
				proven = append(proven, v)
			}
		}
	}
	return proven
}

func exceeds(got, want string) bool {
	g, gErr := strconv.ParseFloat(got, 64)
	w, wErr := strconv.ParseFloat(want, 64)
	return gErr == nil && wErr == nil && !math.IsNaN(g) && !math.IsNaN(w) && g > w
}
