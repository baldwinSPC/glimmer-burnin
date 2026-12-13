package nodetelemetry

import (
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// NotAvailable is the value of a metric the window could not measure. It is
// the same token runners print, so pkg/runner and pkg/verdict treat it the
// same way: a Required gate on it fails closed.
const NotAvailable = "n/a"

// Aggregates is what a window gives the verdict.
type Aggregates struct {
	// Metrics maps each registered field's contract metric to its window
	// value, or to NotAvailable.
	Metrics map[string]string
	// Reasons maps each NotAvailable metric to why it could not be measured.
	Reasons map[string]string
	// Samples is how many samples fell inside the window.
	Samples int
	// Unreadable is how many reads FAILED, summed over samples: a source that
	// exists and did not answer. Absent-by-design fields are not in it.
	Unreadable int
	// Absent is how many distinct fields (per instance) were absent by design
	// in the window: sources this node does not have.
	Absent int
	// WriteErr is the first error writing the series, if any. The aggregates
	// stay valid: they do not depend on the file.
	WriteErr error
}

// Window is one test's slice of the node series.
type Window struct {
	test   string
	w      io.Writer
	start  time.Time
	n      int
	omit   int
	keys   map[string]*keyAgg
	unread map[string]*unreadTally
	absent map[string]string
	done   bool
	agg    Aggregates
	err    error
}

type keyAgg struct {
	n        int
	min, max float64
	last     float64
	increase float64
}

type unreadTally struct {
	count  int
	reason string
}

func (w *Window) writeLine(v any) {
	if w.w == nil || w.err != nil {
		return
	}
	_, w.err = w.w.Write(marshalLine(v))
}

// add folds one record in. Called with the sampler's lock held.
func (w *Window) add(r Record) {
	if w.done {
		return
	}
	w.n++
	w.omit += len(r.Unreadable)
	for k, v := range r.Values {
		a := w.keys[k]
		if a == nil {
			w.keys[k] = &keyAgg{n: 1, min: v, max: v, last: v}
			continue
		}
		a.n++
		if v < a.min {
			a.min = v
		}
		if v > a.max {
			a.max = v
		}
		if v >= a.last {
			a.increase += v - a.last
		} else {
			// A counter that went down was reset (driver reload, wrap): what
			// it counts now is all new since the reset.
			a.increase += v
		}
		a.last = v
	}
	for k, reason := range r.Unreadable {
		t := w.unread[k]
		if t == nil {
			t = &unreadTally{reason: reason}
			w.unread[k] = t
		}
		t.count++
	}
	for k, reason := range r.NotApplicable {
		if _, ok := w.absent[k]; !ok {
			w.absent[k] = reason
		}
	}
	w.writeLine(line{
		Seq: r.Seq, TS: r.At.UTC().Format(time.RFC3339Nano),
		T:       round3(r.At.Sub(w.start).Seconds()),
		V:       r.Values,
		Omitted: len(r.Unreadable) + len(r.NotApplicable),
	})
}

func round3(x float64) float64 {
	v, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 3, 64), 64)
	return v
}

type summaryLine struct {
	Summary summary `json:"summary"`
}

type summary struct {
	Samples    int                    `json:"samples"`
	Unreadable map[string]unreadEntry `json:"unreadable,omitempty"`
	Absent     map[string]string      `json:"absent,omitempty"`
	Metrics    map[string]string      `json:"metrics"`
	Reasons    map[string]string      `json:"reasons,omitempty"`
}

type unreadEntry struct {
	Count  int    `json:"count"`
	Reason string `json:"reason"`
}

func (w *Window) close() Aggregates {
	if w.done {
		return w.agg
	}
	w.done = true
	agg := Aggregates{Metrics: map[string]string{}, Reasons: map[string]string{}, Samples: w.n, Unreadable: w.omit, Absent: len(w.absent)}
	byField := map[string][]string{}
	for k := range w.keys {
		byField[FieldOf(k)] = append(byField[FieldOf(k)], k)
	}
	for _, f := range Fields() {
		if f.Fold == FoldNone {
			continue
		}
		v, ok, reason := w.fold(f, byField[f.Name])
		switch {
		case ok:
			agg.Metrics[f.Metric] = strconv.FormatFloat(v, 'f', -1, 64)
		case w.failed(f):
			// A source that exists and did not answer is a gap, not n/a: the
			// metric is omitted, so Required and RequiredIfMeasurable alike
			// fail closed on it (#1133).
			agg.Reasons[f.Metric] = "omitted, so a gate on it fails closed: " + reason
		default:
			agg.Metrics[f.Metric] = NotAvailable
			agg.Reasons[f.Metric] = reason
		}
	}
	agg.Metrics["nodeTelemetrySamples"] = strconv.Itoa(w.n)
	agg.Metrics["nodeTelemetryUnreadable"] = strconv.Itoa(w.omit)
	agg.Metrics["nodeTelemetryAbsent"] = strconv.Itoa(len(w.absent))
	sum := summary{Samples: w.n, Metrics: agg.Metrics}
	if len(w.absent) > 0 {
		sum.Absent = w.absent
	}
	if len(agg.Reasons) > 0 {
		sum.Reasons = agg.Reasons
	}
	if len(w.unread) > 0 {
		sum.Unreadable = map[string]unreadEntry{}
		for k, t := range w.unread {
			sum.Unreadable[k] = unreadEntry{Count: t.count, Reason: t.reason}
		}
	}
	w.writeLine(summaryLine{Summary: sum})
	agg.WriteErr = w.err
	w.agg = agg
	return agg
}

// fold reduces every instance of one field to its window value.
func (w *Window) fold(f Field, keys []string) (float64, bool, string) {
	sort.Strings(keys)
	var out float64
	have := false
	for _, k := range keys {
		a := w.keys[k]
		switch f.Fold {
		case FoldMax:
			if !have || a.max > out {
				out = a.max
			}
		case FoldMin:
			if !have || a.min < out {
				out = a.min
			}
		case FoldIncrease:
			if a.n < 2 {
				continue // one reading has no increase to measure
			}
			out += a.increase
		}
		have = true
	}
	if have {
		return out, true, ""
	}
	return 0, false, w.reasonFor(f, len(keys) > 0)
}

// failed reports whether any read of f failed in the window, with samples
// taken and none of its instances read: the case a gate may not set aside.
func (w *Window) failed(f Field) bool {
	if w.n == 0 {
		return false
	}
	for k := range w.unread {
		if FieldOf(k) == f.Name {
			return true
		}
	}
	return false
}

func (w *Window) reasonFor(f Field, someRead bool) string {
	if w.n == 0 {
		return "no node-telemetry sample fell inside the window"
	}
	if someRead {
		return "fewer than two readings of the counter inside the window"
	}
	var reasons []string
	seen := map[string]bool{}
	ks := make([]string, 0, len(w.unread))
	for k := range w.unread {
		if FieldOf(k) == f.Name {
			ks = append(ks, k)
		}
	}
	sort.Strings(ks)
	for _, k := range ks {
		r := w.unread[k].reason
		if !seen[r] {
			seen[r] = true
			reasons = append(reasons, r)
		}
	}
	if len(reasons) == 0 {
		// Only absent-by-design instances: the node does not have the source.
		var as []string
		for k := range w.absent {
			if FieldOf(k) == f.Name {
				as = append(as, k)
			}
		}
		sort.Strings(as)
		for _, k := range as {
			if r := w.absent[k]; !seen[r] {
				seen[r] = true
				reasons = append(reasons, "not on this node: "+r)
			}
		}
	}
	if len(reasons) == 0 {
		return f.Source + " collector reported nothing for " + f.Name
	}
	return strings.Join(reasons, "; ")
}

// MergeInto adds the window's metrics to what a runner reported: a value as a
// metric, NotAvailable as unmeasurable, never a zero. A name the runner
// reported itself, as a value or as unmeasurable, is never overwritten. Both
// maps must be non-nil.
//
// The caller decides whether to merge at all: a runner that reported nothing
// is judged unmeasured, and node readings must not turn it into one that said
// something. `burnin run` (pkg/localrun) and the operator share this rule.
func MergeInto(metrics map[string]string, unmeasurable map[string]bool, agg map[string]string) {
	for name, v := range agg {
		if _, ok := metrics[name]; ok || unmeasurable[name] {
			continue
		}
		if v == NotAvailable {
			unmeasurable[name] = true
			continue
		}
		metrics[name] = v
	}
}
