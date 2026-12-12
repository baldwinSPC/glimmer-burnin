package metrics

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// This file is the operator's OWN health, as distinct from the per-run
// exposition in metrics.go.
//
// The two differ in when they exist. metrics.go reflects a run only when the
// run's profile names a Prometheus BurnInSink, and forgets it when the run is
// swept. Nothing in it can tell an operator that runs are piling up, that a
// sink has been failing for an hour, or that a run has held hardware for three
// days. These series are always on, need no sink, and are bounded by design:
//
//   - the run-shaped ones (runs by phase, oldest running run, cordoned nodes)
//     are computed AT SCRAPE TIME from the informer cache rather than
//     maintained as events arrive. A gauge that is incremented on a transition
//     drifts the first time a transition is missed or the manager restarts; a
//     gauge recomputed from the objects cannot. It also means nothing here is
//     lost on restart, which an event counter would be.
//   - the counters are labelled by small closed sets (an outcome, a delivery
//     reason), never by run, node or sink name.
//
// Reconcile duration and reconcile errors are deliberately NOT redefined here.
// controller-runtime already exports controller_runtime_reconcile_time_seconds
// and controller_runtime_reconcile_errors_total per controller on the same
// registry; a second copy under a burnin_ name would be two series that can
// disagree about the same thing. The dashboard and the alerts use the built-in
// ones.

// Operator is the package-level instance, registered on controller-runtime's
// registry by init so the manager's existing /metrics endpoint serves it.
var Operator = newOperatorMetrics()

func init() {
	if err := Operator.Register(ctrlmetrics.Registry); err != nil {
		panic("glimmer-burnin: registering operator metrics: " + err.Error())
	}
}

// scrapeTimeout bounds the cache list a scrape performs. The list is served
// from memory, so this is a backstop for a wedged cache, not a tuning knob.
const scrapeTimeout = 5 * time.Second

// observablePhases are every phase a BurnInRun can be in. Each is emitted on
// every scrape, zero included: an alert on `burnin_operator_runs{phase="Error"}`
// must be able to see the series at zero rather than have it absent until the
// first failure, and rate()/increase() over a series that appears from nothing
// loses the first step.
var observablePhases = []burninv1alpha1.RunPhase{
	burninv1alpha1.RunPending,
	burninv1alpha1.RunRunning,
	burninv1alpha1.RunPassed,
	burninv1alpha1.RunFailed,
	burninv1alpha1.RunError,
	burninv1alpha1.RunCancelled,
}

// OperatorMetrics holds the always-on operator series.
type OperatorMetrics struct {
	attempts   *prometheus.CounterVec
	deliveries *prometheus.CounterVec
	scrapeErrs prometheus.Counter

	runs      *prometheus.Desc
	oldest    *prometheus.Desc
	cordoned  *prometheus.Desc
	mu        sync.RWMutex
	reader    client.Reader
	now       func() time.Time
	collected []prometheus.Collector
}

func newOperatorMetrics() *OperatorMetrics {
	m := &OperatorMetrics{now: time.Now}
	m.attempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "burnin_operator_attempts_total",
		Help: "Test attempts that reached a verdict, by outcome (Passed, Failed, Error, Skipped). " +
			"A retried test counts once per attempt. Resets when the operator restarts; use increase().",
	}, []string{"outcome"})
	m.deliveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "burnin_operator_sink_deliveries_total",
		Help: "Sink deliveries by result: ok, build_error (the sink could not be " +
			"constructed, e.g. a missing token Secret) or send_error (retries exhausted or a permanent " +
			"rejection). A sink that cannot be fetched at all is logged but not counted here.",
	}, []string{"result"})
	m.scrapeErrs = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "burnin_operator_run_scrape_errors_total",
		Help: "Scrapes on which the run-derived series could not be computed because the run list failed.",
	})
	m.runs = prometheus.NewDesc("burnin_operator_runs",
		"BurnInRuns currently existing, by phase. Computed from the informer cache at scrape time.",
		[]string{"phase"}, nil)
	m.oldest = prometheus.NewDesc("burnin_operator_oldest_running_run_age_seconds",
		"Age of the longest-running BurnInRun in phase Running, from status.startedAt. 0 when none is running.",
		nil, nil)
	m.cordoned = prometheus.NewDesc("burnin_operator_cordoned_nodes",
		"Nodes a run currently holds cordoned (status.cordonedNodes). Series exist only for runs holding at least one; "+
			"a terminal phase here means a run is sitting on hardware it should have released.",
		[]string{"namespace", "run", "phase"}, nil)
	m.collected = []prometheus.Collector{m.attempts, m.deliveries, m.scrapeErrs, m}
	return m
}

// Register registers every series on r.
func (m *OperatorMetrics) Register(r prometheus.Registerer) error {
	for _, c := range m.collected {
		if err := r.Register(c); err != nil {
			return err
		}
	}
	return nil
}

// Names lists the fully-qualified name of every series this type can emit. It
// exists so a guard can check that the dashboard and alerts shipped in the chart
// name series that really exist; a renamed metric must fail a test, not leave a
// panel empty.
func (m *OperatorMetrics) Names() []string {
	var names []string
	for _, c := range m.collected {
		ch := make(chan *prometheus.Desc, 16)
		go func() { c.Describe(ch); close(ch) }()
		for d := range ch {
			names = append(names, descName(d))
		}
	}
	sort.Strings(names)
	return names
}

func descName(d *prometheus.Desc) string {
	// Desc has no accessor for its name; its String form is stable:
	// Desc{fqName: "x", help: ...
	s := d.String()
	const key = `fqName: "`
	i := strings.Index(s, key)
	if i < 0 {
		return ""
	}
	s = s[i+len(key):]
	return s[:strings.Index(s, `"`)]
}

// Watch gives the run-derived series something to read. Until it is called
// (and in any test that does not), those series are simply absent; the counters
// work regardless. Safe to call more than once: the last reader wins.
func (m *OperatorMetrics) Watch(r client.Reader) {
	m.mu.Lock()
	m.reader = r
	m.mu.Unlock()
}

// AttemptFinished counts one test attempt reaching a verdict.
func (m *OperatorMetrics) AttemptFinished(outcome burninv1alpha1.RunPhase) {
	m.attempts.WithLabelValues(string(outcome)).Inc()
}

// Delivery results.
const (
	DeliveryOK         = "ok"
	DeliveryBuildError = "build_error"
	DeliverySendError  = "send_error"
)

// DeliveryAttempted counts one delivery with the given result.
func (m *OperatorMetrics) DeliveryAttempted(result string) {
	m.deliveries.WithLabelValues(result).Inc()
}

// Describe implements prometheus.Collector for the run-derived series.
func (m *OperatorMetrics) Describe(ch chan<- *prometheus.Desc) {
	ch <- m.runs
	ch <- m.oldest
	ch <- m.cordoned
}

// Collect implements prometheus.Collector for the run-derived series.
func (m *OperatorMetrics) Collect(ch chan<- prometheus.Metric) {
	m.mu.RLock()
	reader := m.reader
	m.mu.RUnlock()
	if reader == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), scrapeTimeout)
	defer cancel()
	var list burninv1alpha1.BurnInRunList
	if err := reader.List(ctx, &list); err != nil {
		m.scrapeErrs.Inc()
		return
	}

	counts := map[burninv1alpha1.RunPhase]int{}
	var oldest time.Duration
	now := m.now()
	for i := range list.Items {
		run := &list.Items[i]
		phase := run.Status.Phase
		if phase == "" {
			phase = burninv1alpha1.RunPending
		}
		counts[phase]++
		if phase == burninv1alpha1.RunRunning && run.Status.StartedAt != nil {
			if age := now.Sub(run.Status.StartedAt.Time); age > oldest {
				oldest = age
			}
		}
		if n := len(run.Status.CordonedNodes); n > 0 {
			ch <- prometheus.MustNewConstMetric(m.cordoned, prometheus.GaugeValue, float64(n),
				run.Namespace, run.Name, string(phase))
		}
	}
	for _, p := range observablePhases {
		ch <- prometheus.MustNewConstMetric(m.runs, prometheus.GaugeValue, float64(counts[p]), string(p))
	}
	ch <- prometheus.MustNewConstMetric(m.oldest, prometheus.GaugeValue, oldest.Seconds())
}

// DeliveryCounter returns the live counter for a delivery result. It exists for
// tests in other packages, which cannot reach the vec.
func (m *OperatorMetrics) DeliveryCounter(result string) prometheus.Counter {
	return m.deliveries.WithLabelValues(result)
}
