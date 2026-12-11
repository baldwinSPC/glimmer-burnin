// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

import (
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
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
		run.Annotations = map[string]string{powerSyncAnnotation: request}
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
		want := int64(executionDurationSeconds(&swingTest("x").Spec)+deadlineGraceSeconds) + 90 + 30
		if d := pod.Spec.ActiveDeadlineSeconds; d == nil || *d != want {
			t.Errorf("%s: activeDeadlineSeconds = %v, want %d (duration + grace + lead + one period)", node, d, want)
		}
	}
	if _, ok := h.run("r").Annotations[powerSyncPinnedAnnotation]; !ok {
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
