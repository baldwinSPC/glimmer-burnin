package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// ─── Mixed-load stages and node-major order (stages.go) ───────────────────────

func stageSoak(name string, seconds int32) *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:            burninv1alpha1.KindThermalSoak,
			Scope:           burninv1alpha1.ScopeNode,
			DurationSeconds: seconds,
		},
	}
}

// measured is a runner that reported something: an exit 0 with no output is
// not a Pass once a run refuses to pass on no evidence.
const measured = "miscompares=0\n"

func staged(name, stage string) burninv1alpha1.ProfileTest {
	return burninv1alpha1.ProfileTest{TestRef: name, Stage: stage}
}

// podsByTest is the run's live pods keyed by test, then node.
func (h *harness) podsByTest(runName string) map[string]map[string]bool {
	h.t.Helper()
	out := map[string]map[string]bool{}
	for _, pod := range h.livePods(runName) {
		test := pod.Labels[labelTest()]
		if out[test] == nil {
			out[test] = map[string]bool{}
		}
		out[test][pod.Labels[labelNode()]] = true
	}
	return out
}

// THE FEATURE. Two members of a stage are on the node at the same time, and the
// test after the stage waits for both. Without sweepOn the sweep stops at the
// first member and the second runs only once the first has finished everywhere.
func TestStage_MembersRunConcurrentlyOnTheNode(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		stageSoak("soak", 600),
		healthTest("health"),
		smokeTest("after"),
		profile("mixed", nil, false, staged("soak", "mix"), staged("health", "mix"), testRef("after")),
		newRun("run1", "mixed", "spark-a"),
	)

	h.reconcile("run1") // pins the plan
	h.reconcile("run1")
	live := h.podsByTest("run1")
	if !live["soak"]["spark-a"] || !live["health"]["spark-a"] {
		t.Fatalf("live pods = %v, want both stage members on spark-a at once", live)
	}
	if live["after"] != nil {
		t.Fatalf("the test after the stage started before the stage finished: %v", live)
	}
	for _, pod := range h.livePods("run1") {
		h.startPod(pod)
	}
	h.reconcile("run1")

	// Ten minutes of combined load, then both finish.
	h.nowVal = h.nowVal.Add(10 * time.Minute)
	for _, pod := range h.livePods("run1") {
		h.finishPod(pod, 0, measured, "Completed")
	}
	h.reconcile("run1")

	got := h.run("run1")
	if len(got.Status.Stages) != 1 {
		t.Fatalf("stages = %+v, want one record for (mix, spark-a)", got.Status.Stages)
	}
	st := got.Status.Stages[0]
	if st.Name != "mix" || st.Node != "spark-a" || st.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("stage = %+v, want mix/spark-a Passed", st)
	}
	if st.OverlapSeconds != 600 {
		t.Errorf("overlapSeconds = %d, want 600 — the members ran together for the whole window", st.OverlapSeconds)
	}
	if st.WindowSeconds != 600 {
		t.Errorf("windowSeconds = %d, want 600", st.WindowSeconds)
	}

	h.reconcile("run1")
	if live := h.podsByTest("run1"); !live["after"]["spark-a"] {
		t.Fatalf("live pods = %v, want the test after the stage running once the stage settled", live)
	}
}

// The combined window: the shorter member is pinned to the longer one's
// duration, so the node is under every load for the whole stage.
func TestStage_MembersShareOneWindow(t *testing.T) {
	short := healthTest("health")
	short.Spec.DurationSeconds = 60
	h := newHarness(t,
		gb10Node("spark-a"),
		stageSoak("soak", 1800),
		short,
		smokeTest("smoke"),
		profile("mixed", nil, false, staged("soak", "mix"), staged("health", "mix"), staged("smoke", "mix")),
		newRun("run1", "mixed", "spark-a"),
	)
	h.reconcile("run1") // pins the plan
	h.reconcile("run1")

	pods := map[string]string{}
	for _, pod := range h.livePods("run1") {
		pods[pod.Labels[labelTest()]] = envOf(pod, "BURNIN_DURATION_SECONDS")
	}
	if pods["health"] != "1800" || pods["soak"] != "1800" {
		t.Errorf("durations = %v, want both duration-honouring members at the stage window of 1800", pods)
	}
	// A burst-only kind does not read the duration and is not given one.
	if pods["smoke"] == "1800" {
		t.Errorf("compute-smoke was pinned to the stage window — it is burst-only and must keep its own deadline")
	}
}

// FAIL CLOSED. A member retried after its sibling has finished runs alone. Both
// pass, but the node was never under both loads at once, so the stage's claim was
// never tested: the stage is an Error and so is the run.
func TestStage_MembersThatNeverOverlappedAreAnError(t *testing.T) {
	run := newRun("run1", "mixed", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(1)
	h := newHarness(t,
		gb10Node("spark-a"),
		stageSoak("soak", 600),
		healthTest("health"),
		profile("mixed", nil, false, staged("soak", "mix"), staged("health", "mix")),
		run,
	)

	h.reconcile("run1") // pins the plan
	h.reconcile("run1")
	for _, pod := range h.livePods("run1") {
		h.startPod(pod)
	}
	h.reconcile("run1")
	h.nowVal = h.nowVal.Add(10 * time.Minute)
	// The soak passes; host-health dies at the very end, machinery not hardware.
	for _, pod := range h.livePods("run1") {
		if pod.Labels[labelTest()] == "health" {
			h.finishPod(pod, 137, "", "OOMKilled")
		} else {
			h.finishPod(pod, 0, measured, "Completed")
		}
	}
	h.reconcile("run1") // harvests the error
	h.reconcile("run1") // launches the retry

	// The retry runs alone.
	h.nowVal = h.nowVal.Add(time.Minute)
	retried := h.livePods("run1")
	if len(retried) != 1 || retried[0].Labels[labelTest()] != "health" {
		t.Fatalf("live pods = %v, want only the host-health retry", h.podsByTest("run1"))
	}
	h.startPod(retried[0])
	h.reconcile("run1")
	h.nowVal = h.nowVal.Add(10 * time.Minute)
	h.finishPod(retried[0], 0, measured, "Completed")
	h.reconcileUntilSettled("run1")

	got := h.run("run1")
	for _, res := range got.Status.Results {
		if res.Phase != burninv1alpha1.RunPassed {
			t.Fatalf("result %s = %s, want every member Passed on its own", res.Name, res.Phase)
		}
	}
	if len(got.Status.Stages) != 1 || got.Status.Stages[0].Phase != burninv1alpha1.RunError {
		t.Fatalf("stages = %+v, want the stage Error: its members never ran together", got.Status.Stages)
	}
	if !strings.Contains(got.Status.Stages[0].Message, "never ran at the same time") {
		t.Errorf("stage message = %q", got.Status.Stages[0].Message)
	}
	if got.Status.Phase != burninv1alpha1.RunError {
		t.Errorf("run phase = %s, want Error — a required stage's combined load was never applied", got.Status.Phase)
	}
}

// The heat declaration survives a stage. A non-sustained member is cordoned in
// the same pass as a soak, and later retried beside it; neither may withdraw the
// declaration the soak needs, or the node's thermal watchdog drains the soak.
func TestStage_NonSustainedMemberKeepsTheSoaksHeatDeclaration(t *testing.T) {
	run := newRun("run1", "mixed", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(1)
	h := newHarness(t,
		gb10Node("spark-a"),
		stageSoak("soak", 3600),
		healthTest("health"),
		// The soak is listed FIRST: plan order alone would cordon for host-health
		// last and withdraw the soak's declaration.
		profile("mixed", nil, false, staged("soak", "mix"), staged("health", "mix")),
		run,
	)

	h.reconcile("run1") // pins the plan
	h.reconcile("run1")
	assertDeclaresHeat(t, h.node("spark-a"), "uid-run1", h.nowVal)

	for _, pod := range h.livePods("run1") {
		h.startPod(pod)
	}
	h.reconcile("run1")
	h.nowVal = h.nowVal.Add(time.Minute)
	for _, pod := range h.livePods("run1") {
		if pod.Labels[labelTest()] == "health" {
			h.finishPod(pod, 137, "", "OOMKilled")
		}
	}
	h.reconcile("run1") // harvests the error
	h.reconcile("run1") // relaunches host-health beside the running soak
	if live := h.podsByTest("run1"); !live["health"]["spark-a"] || !live["soak"]["spark-a"] {
		t.Fatalf("live pods = %v, want the host-health retry beside the soak", live)
	}
	assertDeclaresHeat(t, h.node("spark-a"), "uid-run1", h.nowVal)
}

// NODE-MAJOR. At a cap of one, the first node runs its whole profile before the
// second node starts anything, and it stays cordoned between its tests.
func TestNodeMajor_EachNodeRunsItsWholeProfileFirst(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a", "spark-b")
	run.Spec.Order = burninv1alpha1.OrderNodeMajor
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("pre"),
		healthTest("post"),
		profile("acceptance", nil, false, testRef("pre"), testRef("post")),
		run,
	)
	h.reconcile("run1") // pins the plan

	step := func(want string) {
		t.Helper()
		// A pass that harvests does not also launch: up to two passes, the
		// first settling the previous test, the second starting the next.
		var live []*corev1.Pod
		for i := 0; i < 2 && len(live) == 0; i++ {
			h.reconcile("run1")
			live = h.livePods("run1")
		}
		if len(live) != 1 {
			t.Fatalf("live pods = %v, want exactly %s", h.podsByTest("run1"), want)
		}
		got := live[0].Labels[labelTest()] + "@" + live[0].Labels[labelNode()]
		if got != want {
			t.Fatalf("running %s, want %s — node-major runs a node's whole profile before the next node", got, want)
		}
		h.startPod(live[0])
		h.reconcile("run1")
		h.nowVal = h.nowVal.Add(time.Minute)
		h.finishPod(live[0], 0, fp4Stdout, "Completed")
	}
	step("pre@spark-a")
	step("post@spark-a")
	if c := h.cordonedNodes(); len(c) != 1 || c[0] != "spark-a" {
		// Still held at this instant: post's pod has finished but not been
		// harvested, and nothing has been released in between.
		t.Fatalf("cordoned = %v, want spark-a held across its profile", c)
	}
	step("pre@spark-b")
	step("post@spark-b")
	h.reconcileUntilSettled("run1")
	if got := h.run("run1"); got.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %s: %+v", got.Status.Phase, got.Status.Results)
	}
	h.assertNoStrandedCordons()
}

// The hold between a node's tests. A suspended pass harvests but launches
// nothing, so a node-major node sits between two of its tests with no open
// result and no pod. It must still be held: released, its cordon goes back to
// the scheduler mid-profile and, on resume, the next target takes its slot.
func TestNodeMajor_HoldsANodeBetweenItsTests(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a", "spark-b")
	run.Spec.Order = burninv1alpha1.OrderNodeMajor
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("pre"),
		healthTest("post"),
		profile("acceptance", nil, false, testRef("pre"), testRef("post")),
		run,
	)
	h.reconcile("run1") // pins the plan
	h.reconcile("run1")
	live := h.livePods("run1")
	if len(live) != 1 {
		t.Fatalf("live pods = %v", h.podsByTest("run1"))
	}
	h.startPod(live[0])
	h.reconcile("run1")

	setSuspend := func(v bool) {
		t.Helper()
		got := h.run("run1")
		got.Spec.Suspend = &v
		if err := h.c.Update(context.Background(), got); err != nil {
			t.Fatal(err)
		}
	}
	setSuspend(true)
	h.finishPod(live[0], 0, fp4Stdout, "Completed")
	h.reconcile("run1")
	h.reconcile("run1")
	if c := h.cordonedNodes(); len(c) != 1 || c[0] != "spark-a" {
		t.Fatalf("cordoned = %v while suspended between spark-a's tests, want spark-a still held", c)
	}

	setSuspend(false)
	for i := 0; i < 3 && len(h.livePods("run1")) == 0; i++ {
		h.reconcile("run1")
	}
	live = h.livePods("run1")
	if len(live) != 1 || live[0].Labels[labelTest()] != "post" || live[0].Labels[labelNode()] != "spark-a" {
		t.Fatalf("live pods = %v after resume, want post on spark-a", h.podsByTest("run1"))
	}
}

// The same profile test-major, for contrast: the first test runs on both nodes
// before the second test runs on either.
func TestTestMajor_IsStillTheDefault(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("pre"),
		healthTest("post"),
		profile("acceptance", nil, false, testRef("pre"), testRef("post")),
		newRun("run1", "acceptance", "spark-a", "spark-b"),
	)
	var order []string
	for i := 0; i < 20 && len(order) < 4; i++ {
		h.reconcile("run1")
		for _, pod := range h.livePods("run1") {
			order = append(order, pod.Labels[labelTest()]+"@"+pod.Labels[labelNode()])
			h.startPod(pod)
			h.finishPod(pod, 0, fp4Stdout, "Completed")
		}
	}
	want := "pre@spark-a pre@spark-b post@spark-a post@spark-b"
	if got := strings.Join(order, " "); got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
}

// ─── Plan-time refusals ───────────────────────────────────────────────────────

func stagePlan(tests ...plannedTest) *plan {
	return &plan{Version: 1, Targets: []string{"a", "b"}, Tests: tests}
}

func member(name, stage string, kind burninv1alpha1.TestKind, mutate ...func(*burninv1alpha1.BurnInTestSpec)) plannedTest {
	t := plannedTest{Name: name, Required: true, Stage: stage, Spec: burninv1alpha1.BurnInTestSpec{
		Kind: kind, Scope: burninv1alpha1.ScopeNode, DurationSeconds: 300,
	}}
	for _, m := range mutate {
		m(&t.Spec)
	}
	return t
}

func TestPlanStages_Refusals(t *testing.T) {
	cases := []struct {
		name  string
		p     *plan
		order burninv1alpha1.ExecutionOrder
		want  string
	}{{
		name: "not adjacent",
		p: stagePlan(member("a", "mix", burninv1alpha1.KindThermalSoak), member("x", "", burninv1alpha1.KindHostHealth),
			member("b", "mix", burninv1alpha1.KindHostHealth)),
		want: "adjacent",
	}, {
		name: "one member",
		p:    stagePlan(member("a", "mix", burninv1alpha1.KindThermalSoak), member("x", "", burninv1alpha1.KindHostHealth)),
		want: "one member",
	}, {
		name: "segmented",
		p: stagePlan(member("a", "mix", burninv1alpha1.KindThermalSoak, func(s *burninv1alpha1.BurnInTestSpec) {
			s.Soak = &burninv1alpha1.SoakSpec{SegmentSeconds: 300}
		}), member("b", "mix", burninv1alpha1.KindHostHealth)),
		want: "segmented",
	}, {
		name: "repeated",
		p: stagePlan(member("a", "mix", burninv1alpha1.KindThermalSoak, func(s *burninv1alpha1.BurnInTestSpec) {
			s.RepeatCount = int32p(3)
		}), member("b", "mix", burninv1alpha1.KindHostHealth)),
		want: "repeats",
	}, {
		name: "node-major with a pair",
		p: stagePlan(member("a", "", burninv1alpha1.KindThermalSoak), member("ib", "", burninv1alpha1.KindIBWriteBW,
			func(s *burninv1alpha1.BurnInTestSpec) { s.Scope = burninv1alpha1.ScopePair })),
		order: burninv1alpha1.OrderNodeMajor,
		want:  "Pair scope",
	}, {
		name:  "unknown order",
		p:     stagePlan(member("a", "", burninv1alpha1.KindThermalSoak)),
		order: "Sideways",
		want:  "neither",
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := planStages(tc.p, "", tc.order)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestPlanStages_OrderAndPinning(t *testing.T) {
	// A profile with no stages and no order plans exactly as before: nothing
	// pinned, nothing reordered.
	p := stagePlan(member("a", "", burninv1alpha1.KindThermalSoak), member("b", "", burninv1alpha1.KindHostHealth))
	if err := planStages(p, "", ""); err != nil {
		t.Fatal(err)
	}
	if p.Order != "" || p.Tests[0].Name != "a" {
		t.Fatalf("plan changed for a profile that asked for nothing: %+v", p)
	}

	// The run's order beats the profile's.
	p = stagePlan(member("a", "", burninv1alpha1.KindThermalSoak))
	if err := planStages(p, burninv1alpha1.OrderNodeMajor, burninv1alpha1.OrderTestMajor); err != nil || p.Order != "" {
		t.Fatalf("order = %q (%v), want the run's TestMajor", p.Order, err)
	}
	p = stagePlan(member("a", "", burninv1alpha1.KindThermalSoak))
	if err := planStages(p, burninv1alpha1.OrderNodeMajor, ""); err != nil || p.Order != burninv1alpha1.OrderNodeMajor {
		t.Fatalf("order = %q (%v), want the profile's NodeMajor", p.Order, err)
	}

	// Sustained members are swept last within their stage.
	p = stagePlan(
		member("soak", "mix", burninv1alpha1.KindThermalSoak, func(s *burninv1alpha1.BurnInTestSpec) { s.DurationSeconds = 900 }),
		member("health", "mix", burninv1alpha1.KindHostHealth),
		member("tail", "", burninv1alpha1.KindHostHealth),
	)
	if err := planStages(p, "", ""); err != nil {
		t.Fatal(err)
	}
	if p.Tests[0].Name != "health" || p.Tests[1].Name != "soak" || p.Tests[2].Name != "tail" {
		t.Fatalf("order = %s %s %s, want health soak tail", p.Tests[0].Name, p.Tests[1].Name, p.Tests[2].Name)
	}
	if p.Tests[0].Spec.DurationSeconds != 900 || p.Tests[2].Spec.DurationSeconds != 300 {
		t.Fatalf("durations = %d / %d, want the member pinned to 900 and the non-member left at 300",
			p.Tests[0].Spec.DurationSeconds, p.Tests[2].Spec.DurationSeconds)
	}
}

// The fold's precedence, and a Fail is never masked by an overlap question.
func TestFoldStage_Precedence(t *testing.T) {
	at := func(s, e int) (*metav1.Time, *metav1.Time) {
		a := metav1.NewTime(time.Unix(int64(s), 0))
		b := metav1.NewTime(time.Unix(int64(e), 0))
		return &a, &b
	}
	res := func(name string, phase burninv1alpha1.RunPhase, s, e int) *burninv1alpha1.TestResult {
		a, b := at(s, e)
		return &burninv1alpha1.TestResult{Name: name, Phase: phase, StartedAt: a, FinishedAt: b}
	}
	members := []plannedTest{member("a", "mix", burninv1alpha1.KindThermalSoak), member("b", "mix", burninv1alpha1.KindHostHealth)}
	now := time.Unix(1000, 0)

	cases := []struct {
		name    string
		results []*burninv1alpha1.TestResult
		want    burninv1alpha1.RunPhase
		overlap int64
	}{
		{"both pass together", []*burninv1alpha1.TestResult{res("a", "Passed", 0, 300), res("b", "Passed", 100, 400)}, "Passed", 200},
		{"both pass apart", []*burninv1alpha1.TestResult{res("a", "Passed", 0, 300), res("b", "Passed", 300, 600)}, "Error", 0},
		{"fail apart stays Fail", []*burninv1alpha1.TestResult{res("a", "Failed", 0, 300), res("b", "Passed", 300, 600)}, "Failed", 0},
		{"error beats fail", []*burninv1alpha1.TestResult{res("a", "Failed", 0, 300), res("b", "Error", 0, 300)}, "Error", 300},
		{"one skipped", []*burninv1alpha1.TestResult{res("a", "Passed", 0, 300), res("b", "Skipped", 0, 1)}, "Skipped", 300},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := foldStage("mix", "a", members, tc.results, now)
			if got.Phase != tc.want || got.OverlapSeconds != tc.overlap {
				t.Fatalf("phase=%s overlap=%d (%s), want %s / %d", got.Phase, got.OverlapSeconds, got.Message, tc.want, tc.overlap)
			}
		})
	}
}
