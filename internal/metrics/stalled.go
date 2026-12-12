package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// runStalled is 1 while a run has made no progress for its stall window and is
// absent otherwise. Kept apart from the Exporter, which is fed delivery
// envelopes: a stall is a property of the live object between deliveries, so
// the reconciler sets it directly. Registered on controller-runtime's registry
// like everything else the manager serves.
var runStalled = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "burnin_run_stalled",
	Help: "1 while a BurnInRun has made no progress (no attempt recorded, no result or pod phase change) for its stall window. Absent when the run is progressing or has finished. A stall does not end the run; the deadline does, as Error.",
}, []string{"namespace", "run"})

func init() {
	if err := ctrlmetrics.Registry.Register(runStalled); err != nil {
		panic("glimmer-burnin: registering burnin_run_stalled: " + err.Error())
	}
}

// SetRunStalled publishes the stalled gauge for a run, or removes its series
// when it is not stalled so a healthy fleet exports nothing.
func SetRunStalled(namespace, run string, stalled bool) {
	if !stalled {
		ClearRunStalled(namespace, run)
		return
	}
	runStalled.WithLabelValues(namespace, run).Set(1)
}

// ClearRunStalled removes a run's stalled series.
func ClearRunStalled(namespace, run string) {
	runStalled.DeleteLabelValues(namespace, run)
}

// RunStalledValue reports the gauge for one run and whether a series exists.
// For tests and diagnostics; it never creates a series.
func RunStalledValue(namespace, run string) (float64, bool) {
	reg := prometheus.NewRegistry()
	if err := reg.Register(runStalled); err != nil {
		return 0, false
	}
	mfs, err := reg.Gather()
	if err != nil {
		return 0, false
	}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			var ns, name string
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "namespace":
					ns = l.GetValue()
				case "run":
					name = l.GetValue()
				}
			}
			if ns == namespace && name == run {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}
