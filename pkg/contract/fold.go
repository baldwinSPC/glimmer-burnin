package contract

import (
	"math"
	"sort"
	"strconv"
)

// FoldMetrics combines one clean window's metrics into a running aggregate,
// each name by the Aggregation it declares (AggregationFor). Attribution names
// (the worst device's index and bus address) move as a set with the window
// whose reading of the kind's AttributionSubject the aggregate keeps.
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
func FoldMetrics(kind TestKind, agg, next map[string]string) map[string]string {
	if len(next) == 0 {
		return agg
	}
	out := make(map[string]string, len(agg)+len(next))
	for name, raw := range agg {
		out[name] = raw
	}
	moves := attributionMoves(kind, agg, next)
	for name, raw := range next {
		rule := AggregationFor(name)
		if rule == AggAttribution {
			continue // foldAttribution, below, as a set
		}
		prior, seen := out[name]
		if !seen {
			out[name] = raw
			continue
		}
		out[name] = combineMetric(rule, prior, raw)
	}
	if moves {
		foldAttribution(out, next)
	}
	return out
}

// foldAttribution replaces the aggregate's attribution with this window's, AS A
// SET: a name this window did not report is removed rather than left behind, or
// an index from one window would sit beside a bus address from another and the
// two would name different slots.
func foldAttribution(out, next map[string]string) {
	for name := range out {
		if AggregationFor(name) == AggAttribution {
			if _, ok := next[name]; !ok {
				delete(out, name)
			}
		}
	}
	for name, raw := range next {
		if AggregationFor(name) == AggAttribution {
			out[name] = raw
		}
	}
}

// attributionMoves reports whether this window's attribution replaces the
// aggregate's: whether this window's reading of the kind's attribution subject
// is the one the aggregate now keeps.
//
// The rule mirrors combineMetric so the two can never disagree about which
// window won. A strictly lower reading under Min (higher under Max) moves it; a
// tie keeps the earlier window, as combineMetric keeps the earlier string; a
// non-finite reading poisons the subject from this window and so moves it, and
// once poisoned nothing moves it again. A window that did not report the
// subject cannot have set it and moves nothing — unless no window ever has, in
// which case there is no figure to follow and the attribution is simply the
// latest, which is the Last behaviour a kind with no subject gets too.
func attributionMoves(kind TestKind, agg, next map[string]string) bool {
	subject, ok := AttributionSubject(kind)
	if !ok {
		return true
	}
	rule := AggregationFor(subject)
	if rule != AggMin && rule != AggMax {
		return true
	}
	b, nextHas := next[subject]
	a, aggHas := agg[subject]
	switch {
	case !nextHas:
		return !aggHas
	case !aggHas:
		return true
	}
	av, aOK := finiteValue(a)
	if !aOK {
		return false
	}
	bv, bOK := finiteValue(b)
	if !bOK {
		return true
	}
	if rule == AggMin {
		return bv < av
	}
	return bv > av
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
