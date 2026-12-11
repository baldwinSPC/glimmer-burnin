package contract

import (
	"math"
	"sort"
	"strconv"
)

// FoldMetrics combines one clean window's metrics into a running aggregate,
// each name by the Aggregation it declares (AggregationFor).
//
// It is HERE, beside the rule it applies, because two dispatchers fold a
// segmented soak: the operator per pod, and `burnin run` per container when it
// journals a soak so the soak can outlive a reboot. A second implementation of
// the fold is the drift docs/bare-metal.md warns about — a node with four
// remapped rows reading as twelve on one path — so both call this one.
//
// The result is a fresh map; agg and next are never written. An unregistered
// name folds Last. Min and Max return one of the two ORIGINAL strings, so a
// runner's own spelling survives. A value that is not a finite number poisons
// Sum, Min and Max and the poison is sticky: a later clean window must not
// launder a broken measurement into an acceptance, and the evaluator fails such
// a value closed under every comparison.
func FoldMetrics(agg, next map[string]string) map[string]string {
	if len(next) == 0 {
		return agg
	}
	out := make(map[string]string, len(agg)+len(next))
	for name, raw := range agg {
		out[name] = raw
	}
	for name, raw := range next {
		prior, seen := out[name]
		if !seen {
			out[name] = raw
			continue
		}
		out[name] = combineMetric(AggregationFor(name), prior, raw)
	}
	return out
}

// FoldUnmeasurable accumulates what a runner DECLARED it could not measure,
// keeping a name only while no window has produced a value for it: a part that
// reported eccErrors in one window evidently can measure it.
func FoldUnmeasurable(prior []string, declared map[string]bool, agg map[string]string) []string {
	set := make(map[string]bool, len(prior)+len(declared))
	for _, name := range prior {
		set[name] = true
	}
	for name := range declared {
		set[name] = true
	}
	out := make([]string, 0, len(set))
	for name := range set {
		if _, measured := agg[name]; measured {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func combineMetric(rule Aggregation, prior, next string) string {
	switch rule {
	case AggSum, AggMin, AggMax:
	default:
		return next
	}

	a, aOK := finiteValue(prior)
	if !aOK {
		return prior
	}
	b, bOK := finiteValue(next)
	if !bOK {
		return next
	}

	switch rule {
	case AggSum:
		return strconv.FormatFloat(a+b, 'f', -1, 64)
	case AggMin:
		if b < a {
			return next
		}
		return prior
	case AggMax:
		if b > a {
			return next
		}
		return prior
	}
	return next
}

func finiteValue(raw string) (float64, bool) {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}
