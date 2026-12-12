package localrun

import (
	"io"
	"maps"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// NodeTelemetry slices the node sampler's series into each attempt's window
// (#949). The caller owns the Sampler and runs it for the length of the run:
// one sampler per node, so concurrent windows share one time base.
//
// Each attempt's window is written through Open and its aggregates (the node*
// contract metrics) are merged into the attempt's metrics BEFORE the verdict,
// so a profile gates them like any runner metric, attributed to the test whose
// window they fell in. A field the node could not read is merged as
// unmeasurable, never as a value.
type NodeTelemetry struct {
	Sampler *nodetelemetry.Sampler
	// Open returns where one attempt's window is written. Nil, or a nil
	// writer, keeps the aggregates only. An error is reported through Warn and
	// the aggregates are still taken: the series is evidence, the verdict does
	// not depend on the file.
	Open func(test string, attempt int32) (io.WriteCloser, error)
	// Warn, when set, receives what went wrong writing a window.
	Warn func(format string, args ...any)
}

// window opens one attempt's window and returns the function that closes it.
// A nil receiver opens nothing.
func (n *NodeTelemetry) window(test string, attempt int32) func() *nodetelemetry.Aggregates {
	if n == nil || n.Sampler == nil {
		return func() *nodetelemetry.Aggregates { return nil }
	}
	var wc io.WriteCloser
	if n.Open != nil {
		var err error
		if wc, err = n.Open(test, attempt); err != nil {
			n.warn("%s attempt %d: node telemetry not filed: %v", test, attempt, err)
			wc = nil
		}
	}
	var w io.Writer
	if wc != nil {
		w = wc
	}
	win := n.Sampler.Open(test, attempt, w)
	return func() *nodetelemetry.Aggregates {
		agg := n.Sampler.Close(win)
		if agg.WriteErr != nil {
			n.warn("%s attempt %d: node telemetry series incomplete: %v", test, attempt, agg.WriteErr)
		}
		if wc != nil {
			if err := wc.Close(); err != nil {
				n.warn("%s attempt %d: node telemetry not filed: %v", test, attempt, err)
			}
		}
		return &agg
	}
}

func (n *NodeTelemetry) warn(format string, args ...any) {
	if n.Warn != nil {
		n.Warn(format, args...)
	}
}

// mergeNodeTelemetry adds a window's aggregates to what the runner reported.
//
// Not when the runner reported nothing at all: that attempt is judged as
// unmeasured (outcome's ReportedNothing rule), and node readings must not turn
// a silent runner into one that "said something". A name the runner itself
// reported is never overwritten.
func mergeNodeTelemetry(parsed runner.Result, agg *nodetelemetry.Aggregates) runner.Result {
	if agg == nil || parsed.ReportedNothing() {
		return parsed
	}
	metrics := maps.Clone(parsed.Metrics)
	if metrics == nil {
		metrics = map[string]string{}
	}
	unmeasurable := maps.Clone(parsed.Unmeasurable)
	if unmeasurable == nil {
		unmeasurable = map[string]bool{}
	}
	for name, v := range agg.Metrics {
		if _, ok := metrics[name]; ok || unmeasurable[name] {
			continue
		}
		if v == nodetelemetry.NotAvailable {
			unmeasurable[name] = true
			continue
		}
		metrics[name] = v
	}
	parsed.Metrics, parsed.Unmeasurable = metrics, unmeasurable
	return parsed
}
