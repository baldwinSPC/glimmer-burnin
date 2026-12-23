// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

import (
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func swingTest(name string) *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:   burninv1alpha1.KindPowerSwing,
			Scope:  burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/power-swing:v1"},
		},
	}
}

func syncRun(name string, request string, cap int32, nodes ...string) *burninv1alpha1.BurnInRun {
	run := withNodeCap(newRun(name, "p", nodes...), cap)
	if request != "" {
		run.Annotations = map[string]string{powerSyncAnnotation(): request}
	}
	return run
}

func syncHarness(t *testing.T, run *burninv1alpha1.BurnInRun, test *burninv1alpha1.BurnInTest) *harness {
	t.Helper()
	objs := []client.Object{run, test, profile("p", nil, false, testRef(test.Name))}
	for _, n := range run.Spec.Target.NodeNames {
		objs = append(objs, gb10Node(n))
	}
	return newHarness(t, objs...)
}

// Every pod of a synchronised test carries the SAME start instant, a full lead
// ahead of now, and the cohort offsets that keep the high phase under the
// ceiling — and its deadline has grown by the wait.
func TestPowerSyncStampsOneSharedScheduleOnEveryPod(t *testing.T) {
	run := syncRun("r", `{"periodMs":30000,"dutyPct":20,"maxHighNodes":1}`, 3, "a", "b", "c")
	h := syncHarness(t, run, swingTest("swing"))
	h.reconcile("r")
	h.reconcile("r")

	pods := h.pods("r")
	if len(pods) != 3 {
		t.Fatalf("got %d pods, want all 3 targets loaded together", len(pods))
	}
	wantStart := h.nowVal.Add(90 * time.Second).UnixNano()
	wantOffset := map[string]string{"a": "0", "b": "10000", "c": "20000"}
	for node, pod := range pods {
		if got := envOf(pod, envSyncStart); got != strconv.FormatInt(wantStart, 10) {
			t.Errorf("%s: %s = %q, want %d (now + leadSeconds)", node, envSyncStart, got, wantStart)
		}
		if got := envOf(pod, envSyncPeriod); got != "30000" {
			t.Errorf("%s: %s = %q", node, envSyncPeriod, got)
		}
		if got := envOf(pod, envSyncDuty); got != "20" {
			t.Errorf("%s: %s = %q", node, envSyncDuty, got)
		}
		if got := envOf(pod, envSyncOffset); got != wantOffset[node] {
			t.Errorf("%s: %s = %q, want %s", node, envSyncOffset, got, wantOffset[node])
		}
		want := int64(executionDurationSeconds(&swingTest("x").Spec)+defaultDeadlineGraceSeconds) + 90 + 30
		if d := pod.Spec.ActiveDeadlineSeconds; d == nil || *d != want {
			t.Errorf("%s: activeDeadlineSeconds = %v, want %d (duration + grace + lead + one period)", node, d, want)
		}
	}
	if _, ok := h.run("r").Annotations[powerSyncPinnedAnnotation()]; !ok {
		t.Error("the validated request was not pinned beside the plan")
	}
}

// A run without the request is untouched: no schedule reaches any runner.
func TestPowerSyncAbsentStampsNothing(t *testing.T) {
	run := syncRun("r", "", 2, "a", "b")
	h := syncHarness(t, run, swingTest("swing"))
	h.reconcile("r")
	h.reconcile("r")
	for node, pod := range h.pods("r") {
		for _, e := range pod.Spec.Containers[0].Env {
			if strings.HasPrefix(e.Name, "BURNIN_SYNC_") {
				t.Errorf("%s: unsynchronised run got %s", node, e.Name)
			}
		}
	}
}

// Each refusal lands before any node is cordoned or any pod exists.
func TestPowerSyncRefusalsAtStart(t *testing.T) {
	cases := []struct {
		name, request string
		cap           int32
		nodes         []string
		test          *burninv1alpha1.BurnInTest
		want          string
	}{
		{"ceiling does not fit", `{"periodMs":20000,"dutyPct":50}`, 4, []string{"a", "b", "c", "d"},
			swingTest("swing"), "facility ceiling"},
		{"concurrency cap below targets", `{}`, 1, []string{"a", "b"}, swingTest("swing"), "maxConcurrentNodes"},
		{"no power-swing test", `{}`, 2, []string{"a", "b"}, smokeTest("smoke"), "no Node-scope"},
		{"unknown field", `{"maxHighNode":4}`, 2, []string{"a", "b"}, swingTest("swing"), "not a valid"},
		{"wait longer than the pod may sit", `{"leadSeconds":230,"periodMs":20000}`, 1, []string{"a"},
			swingTest("swing"), "may wait at most"},
		{"profile sets the schedule itself", `{}`, 1, []string{"a"}, func() *burninv1alpha1.BurnInTest {
			bt := swingTest("swing")
			bt.Spec.Runner.Env = append(bt.Spec.Runner.Env, corev1.EnvVar{Name: "BURNIN_POWER_SWING_ON_SECONDS", Value: "5"})
			return bt
		}(), "BURNIN_POWER_SWING_ON_SECONDS"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := syncRun("r", c.request, c.cap, c.nodes...)
			h := syncHarness(t, run, c.test)
			h.reconcile("r")
			got := h.run("r")
			if got.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", got.Status.Phase)
			}
			if len(h.allPods("r")) != 0 || len(h.cordonedNodes()) != 0 {
				t.Fatal("a refused run must touch nothing")
			}
			msg := ""
			for _, res := range got.Status.Results {
				msg += res.Message
			}
			if !strings.Contains(msg, c.want) {
				t.Errorf("message %q does not mention %q", msg, c.want)
			}
		})
	}
}

// A retry joins the SAME grid, a full lead ahead — never a start in the past,
// and never a fresh grid out of phase with the nodes still stepping.
func TestPowerSyncRetryRejoinsTheGrid(t *testing.T) {
	run := syncRun("r", `{"periodMs":20000,"dutyPct":25,"maxHighNodes":1}`, 2, "a", "b")
	run.Spec.RetryOnErrorLimit = int32p(1)
	h := syncHarness(t, run, swingTest("swing"))
	h.reconcile("r")
	h.reconcile("r")
	first := h.pods("r")
	origin, _ := strconv.ParseInt(envOf(first["a"], envSyncStart), 10, 64)
	for _, p := range first {
		h.startPod(p)
	}

	// Node a came up late and refused; b is still stepping.
	h.nowVal = h.nowVal.Add(5 * time.Minute)
	h.finishPod(first["a"], 3, "POWER_SWING_ERROR: the planned synchronised start passed\n", "Error")
	h.reconcile("r")
	h.reconcile("r")

	retry := h.pods("r")["a"]
	if retry.Name == first["a"].Name {
		t.Fatal("no retry pod was created")
	}
	start, _ := strconv.ParseInt(envOf(retry, envSyncStart), 10, 64)
	if start < h.nowVal.Add(90*time.Second).UnixNano() {
		t.Errorf("retry start %d is less than a full lead ahead of now", start)
	}
	if (start-origin)%int64(20*time.Second) != 0 {
		t.Errorf("retry start %d is off the original grid (origin %d, period 20s)", start, origin)
	}
}

func TestNextSyncStart(t *testing.T) {
	s := powerSyncSpec{PeriodMs: 20000, DutyPct: 50, LeadSeconds: 90, MaxHighNodes: 1}
	now := time.Unix(1750000000, 300)

	if got := nextSyncStart(s, nil, now); got != time.Unix(1750000091, 0).UnixNano() {
		t.Errorf("fresh grid = %d, want now+lead rounded up to a whole second", got)
	}
	ahead := now.Add(80 * time.Second).UnixNano()
	if got := nextSyncStart(s, &ahead, now); got != ahead {
		t.Errorf("a grid still far enough ahead must be reused as is; got %d want %d", got, ahead)
	}
	past := now.Add(-time.Hour).UnixNano()
	got := nextSyncStart(s, &past, now)
	if got < now.Add(90*time.Second).UnixNano() || (got-past)%int64(20*time.Second) != 0 {
		t.Errorf("joining a past grid gave %d: must be on the grid and a full lead ahead", got)
	}
	if got-int64(20*time.Second) >= now.Add(90*time.Second).UnixNano() {
		t.Errorf("joining a past grid gave %d, which skips a usable grid point", got)
	}
}

// THE CEILING. For every accepted schedule, at no instant across a period are
// more than maxHighNodes nodes in the high phase — including the guard, so a
// cohort stepping down late cannot overlap the next one stepping up.
func TestPowerSyncCeilingHoldsForEveryAcceptedSchedule(t *testing.T) {
	for n := 1; n <= 12; n++ {
		for k := int64(1); k <= 5; k++ {
			for _, duty := range []int64{5, 10, 20, 25, 33, 50, 75} {
				s := powerSyncSpec{PeriodMs: 30000, DutyPct: duty, LeadSeconds: 90, MaxHighNodes: k}
				p := &plan{Tests: []plannedTest{{Name: "swing", Spec: swingTest("swing").Spec}}}
				for i := 0; i < n; i++ {
					p.Targets = append(p.Targets, "n"+strconv.Itoa(i))
				}
				if validatePowerSync(s, p, n) != nil {
					continue
				}
				guard := powerSyncGuard.Milliseconds()
				for tMs := int64(0); tMs < s.PeriodMs; tMs += 100 {
					high := int64(0)
					for i := 0; i < n; i++ {
						off := s.offsetMs(i, n)
						phase := ((tMs-off)%s.PeriodMs + s.PeriodMs) % s.PeriodMs
						// High, widened by the guard on the trailing edge.
						if phase < s.onMs()+guard && s.cohorts(n) > 1 || phase < s.onMs() {
							high++
						}
					}
					if high > k {
						t.Fatalf("n=%d maxHighNodes=%d duty=%d: %d nodes high at t=%dms", n, k, duty, high, tMs)
					}
				}
			}
		}
	}
}

func passed(metrics map[string]string) *burninv1alpha1.TestResult {
	return &burninv1alpha1.TestResult{Phase: burninv1alpha1.RunPassed, Metrics: metrics}
}

func TestFoldRackAlignment(t *testing.T) {
	targets := []string{"a", "b", "c", "d"}
	results := map[string]*burninv1alpha1.TestResult{
		// Aligned: 4 + 1 <= 10.
		"a": passed(map[string]string{"syncSteps": "40", "syncStepLagMaxMs": "4", "syncClockMaxErrorMs": "1"}),
		// Late: 12 + 0.5 > 10.
		"b": passed(map[string]string{"syncSteps": "40", "syncStepLagMaxMs": "12", "syncClockMaxErrorMs": "0.5"}),
		// No clock bound (declared n/a, so absent from Metrics): never aligned,
		// however small its lag.
		"c": passed(map[string]string{"syncSteps": "40", "syncStepLagMaxMs": "1"}),
		// d never reported at all.
	}
	a := foldRackAlignment(targets, results, 10)
	if a.Nodes != 4 || a.Reported != 3 || a.Aligned != 1 {
		t.Fatalf("fold = %+v, want 4 nodes, 3 reporting, 1 aligned", a)
	}
	if a.fraction() != 0.25 {
		t.Errorf("aligned fraction = %v, want 0.25", a.fraction())
	}
	// Latest: b at 12.5 ms late on true time; earliest: a's clock could be 1 ms
	// fast. Two steps can be at most 13.5 ms apart.
	if a.SkewMaxMs != 13.5 {
		t.Errorf("skew = %v, want 13.5", a.SkewMaxMs)
	}

	// A failed or errored node is not aligned, whatever its figures say.
	results["a"].Phase = burninv1alpha1.RunError
	if got := foldRackAlignment(targets, results, 10).Aligned; got != 0 {
		t.Errorf("an errored node counted as aligned (%d)", got)
	}

	// The segment aggregate wins over the last attempt's metrics.
	seg := passed(map[string]string{"syncSteps": "1", "syncStepLagMaxMs": "1", "syncClockMaxErrorMs": "0"})
	seg.AggregatedMetrics = map[string]string{"syncSteps": "9", "syncStepLagMaxMs": "30", "syncClockMaxErrorMs": "0"}
	if got := foldRackAlignment([]string{"a"}, map[string]*burninv1alpha1.TestResult{"a": seg}, 10); got.Aligned != 0 || got.SkewMaxMs != 30 {
		t.Errorf("segmented fold = %+v, want the aggregate's 30 ms and not aligned", got)
	}

	// Nothing reported: no skew is claimed.
	if got := foldRackAlignment(targets, nil, 10); got.SkewMaxMs != 0 || got.Reported != 0 || got.Aligned != 0 {
		t.Errorf("empty fold = %+v", got)
	}
}

func swingStdout(lagMs, clkMs string) string {
	out := "sync_steps=40\nsync_step_lag_max_ms=" + lagMs + "\nsync_step_lag_mean_ms=1\n"
	if clkMs != "" {
		out += "sync_clock_max_error_ms=" + clkMs + "\nsync_clock_est_error_ms=0.1\n"
	}
	return out + "miscompares=0\nPOWER_SWING_PASS\n"
}

// End to end: the condition is Unknown while nodes are still stepping, and
// settles to True or False from the per-node results — never touching a phase.
func TestPowerSyncAlignedCondition(t *testing.T) {
	for _, c := range []struct {
		name       string
		bLag, bClk string
		want       metav1.ConditionStatus
	}{
		{"every node within tolerance", "3", "0.5", metav1.ConditionTrue},
		{"one node late", "80", "0.5", metav1.ConditionFalse},
		{"one node with an unsynchronised clock", "3", "", metav1.ConditionFalse},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := syncRun("r", `{"periodMs":30000,"dutyPct":20,"maxHighNodes":2,"alignToleranceMs":20}`, 2, "a", "b")
			h := syncHarness(t, run, swingTest("swing"))
			h.reconcile("r")
			h.reconcile("r")
			pods := h.pods("r")
			for _, p := range pods {
				h.startPod(p)
			}
			h.finishPod(pods["a"], 0, swingStdout("2", "1"), "Completed")
			h.reconcile("r")
			if cond := apimeta.FindStatusCondition(h.run("r").Status.Conditions, conditionPowerSyncAligned); cond == nil ||
				cond.Status != metav1.ConditionUnknown {
				t.Fatalf("with b still stepping the condition is %+v, want Unknown", cond)
			}

			h.finishPod(pods["b"], 0, swingStdout(c.bLag, c.bClk), "Completed")
			h.reconcileUntilSettled("r")
			got := h.run("r")
			cond := apimeta.FindStatusCondition(got.Status.Conditions, conditionPowerSyncAligned)
			if cond == nil || cond.Status != c.want {
				t.Fatalf("condition = %+v, want %s", cond, c.want)
			}
			if got.Status.Phase != burninv1alpha1.RunPassed {
				t.Errorf("phase = %s: alignment is evidence and must never decide the verdict", got.Status.Phase)
			}
		})
	}
}
