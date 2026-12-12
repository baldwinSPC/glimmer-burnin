package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func run(ns, name string, phase burninv1alpha1.RunPhase, started *time.Time, cordoned ...string) *burninv1alpha1.BurnInRun {
	r := &burninv1alpha1.BurnInRun{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	r.Status.Phase = phase
	r.Status.CordonedNodes = cordoned
	if started != nil {
		t := metav1.NewTime(*started)
		r.Status.StartedAt = &t
	}
	return r
}

func newOperator(t *testing.T, objs ...*burninv1alpha1.BurnInRun) (*OperatorMetrics, *prometheus.Registry, time.Time) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := burninv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	for _, o := range objs {
		b = b.WithObjects(o).WithStatusSubresource(o)
	}
	c := b.Build()
	// The fake client persists status only through the status writer.
	for _, o := range objs {
		if err := c.Status().Update(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	m := newOperatorMetrics()
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	m.Watch(c)
	reg := prometheus.NewRegistry()
	if err := m.Register(reg); err != nil {
		t.Fatal(err)
	}
	return m, reg, now
}

func TestOperatorRunsByPhaseOldestAndCordons(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	old, young := now.Add(-50*time.Hour), now.Add(-1*time.Hour)
	_, reg, _ := newOperator(t,
		run("a", "old", burninv1alpha1.RunRunning, &old, "n1", "n2"),
		run("a", "young", burninv1alpha1.RunRunning, &young),
		run("a", "fresh", "", nil), // no phase yet counts as Pending
		run("b", "done", burninv1alpha1.RunPassed, &old),
		run("b", "leaky", burninv1alpha1.RunFailed, &old, "n3"),
	)

	want := `
# HELP burnin_operator_runs BurnInRuns currently existing, by phase. Computed from the informer cache at scrape time.
# TYPE burnin_operator_runs gauge
burnin_operator_runs{phase="Cancelled"} 0
burnin_operator_runs{phase="Error"} 0
burnin_operator_runs{phase="Failed"} 1
burnin_operator_runs{phase="Passed"} 1
burnin_operator_runs{phase="Pending"} 1
burnin_operator_runs{phase="Running"} 2
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "burnin_operator_runs"); err != nil {
		t.Error(err)
	}

	wantOldest := `
# HELP burnin_operator_oldest_running_run_age_seconds Age of the longest-running BurnInRun in phase Running, from status.startedAt. 0 when none is running.
# TYPE burnin_operator_oldest_running_run_age_seconds gauge
burnin_operator_oldest_running_run_age_seconds 180000
`
	// 50h: the Passed run's older start must not count, only Running ones.
	if err := testutil.GatherAndCompare(reg, strings.NewReader(wantOldest), "burnin_operator_oldest_running_run_age_seconds"); err != nil {
		t.Error(err)
	}

	wantCordons := `
# HELP burnin_operator_cordoned_nodes Nodes a run currently holds cordoned (status.cordonedNodes). Series exist only for runs holding at least one; a terminal phase here means a run is sitting on hardware it should have released.
# TYPE burnin_operator_cordoned_nodes gauge
burnin_operator_cordoned_nodes{namespace="a",phase="Running",run="old"} 2
burnin_operator_cordoned_nodes{namespace="b",phase="Failed",run="leaky"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(wantCordons), "burnin_operator_cordoned_nodes"); err != nil {
		t.Error(err)
	}
}

func TestOperatorNoRunningRunReadsZeroNotAbsent(t *testing.T) {
	_, reg, _ := newOperator(t)
	n, err := testutil.GatherAndCount(reg, "burnin_operator_oldest_running_run_age_seconds", "burnin_operator_runs")
	if err != nil {
		t.Fatal(err)
	}
	// 1 age series + one per phase: an alert must see zero, not a missing series.
	if want := 1 + len(observablePhases); n != want {
		t.Errorf("series = %d, want %d", n, want)
	}
}

func TestOperatorCountersEmit(t *testing.T) {
	m, reg, _ := newOperator(t)
	m.AttemptFinished(burninv1alpha1.RunPassed)
	m.AttemptFinished(burninv1alpha1.RunPassed)
	m.AttemptFinished(burninv1alpha1.RunError)
	m.DeliveryAttempted(DeliveryOK)
	m.DeliveryAttempted(DeliverySendError)
	m.DeliveryAttempted(DeliveryBuildError)

	if got := testutil.ToFloat64(m.attempts.WithLabelValues("Passed")); got != 2 {
		t.Errorf("Passed attempts = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.attempts.WithLabelValues("Error")); got != 1 {
		t.Errorf("Error attempts = %v, want 1", got)
	}
	n, err := testutil.GatherAndCount(reg, "burnin_operator_sink_deliveries_total")
	if err != nil || n != 3 {
		t.Errorf("delivery series = %d (%v), want 3 distinct results", n, err)
	}
	if got := testutil.ToFloat64(m.deliveries.WithLabelValues(DeliverySendError)); got != 1 {
		t.Errorf("send_error = %v, want 1", got)
	}
}

func TestOperatorWithoutAReaderEmitsOnlyCounters(t *testing.T) {
	m := newOperatorMetrics()
	reg := prometheus.NewRegistry()
	if err := m.Register(reg); err != nil {
		t.Fatal(err)
	}
	if n, err := testutil.GatherAndCount(reg, "burnin_operator_runs"); err != nil || n != 0 {
		t.Errorf("runs series without a reader = %d (%v), want 0", n, err)
	}
}

func TestOperatorIsRegisteredOnTheControllerRuntimeRegistry(t *testing.T) {
	// Registering a second time must fail with a duplicate, which proves init
	// already put the first copy there.
	if err := Operator.Register(ctrlmetrics.Registry); err == nil {
		t.Fatal("Operator is not registered on controller-runtime's registry")
	}
}

func TestOperatorNamesAreTheRegisteredSeries(t *testing.T) {
	got := strings.Join(Operator.Names(), ",")
	for _, want := range []string{
		"burnin_operator_attempts_total", "burnin_operator_sink_deliveries_total",
		"burnin_operator_runs", "burnin_operator_oldest_running_run_age_seconds",
		"burnin_operator_cordoned_nodes", "burnin_operator_run_scrape_errors_total",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Names() = %s, missing %s", got, want)
		}
	}
}
