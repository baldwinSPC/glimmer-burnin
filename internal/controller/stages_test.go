package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// NEVER RETRIED ALONE. A member that errors after its sibling has finished
// would run its retry alone: a pass from that window says nothing about the
// combined load. So the run's retry budget does not apply to a stage member —
// its Error stands, the stage folds to Error, and so does the run.
func TestStage_AMemberIsNeverRetriedAlone(t *testing.T) {
	run := newRun("run1", "mixed", "spark-a")
	run.Spec.RetryOnErrorLimit = int32p(3)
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
	h.reconcile("run1") // harvests both
	h.reconcile("run1") // a retry would launch here
	if live := h.livePods("run1"); len(live) != 0 {
		t.Fatalf("live pods = %v, want none: a stage member is never retried alone", h.podsByTest("run1"))
	}
	h.reconcileUntilSettled("run1")

	got := h.run("run1")
	for _, res := range got.Status.Results {
		want := burninv1alpha1.RunPassed
		if res.Name == "health" {
			want = burninv1alpha1.RunError
		}
		if res.Phase != want || res.ErrorRetries != 0 {
			t.Fatalf("result %s = %s after %d retries, want %s and no retry", res.Name, res.Phase, res.ErrorRetries, want)
		}
	}
	if len(got.Status.Stages) != 1 || got.Status.Stages[0].Phase != burninv1alpha1.RunError {
		t.Fatalf("stages = %+v, want the stage Error: one member's load was never judged", got.Status.Stages)
	}
	if !strings.Contains(got.Status.Stages[0].Message, `member "health" is Error`) {
		t.Errorf("stage message = %q", got.Status.Stages[0].Message)
	}
	if got.Status.Phase != burninv1alpha1.RunError {
		t.Errorf("run phase = %s, want Error", got.Status.Phase)
	}
}

// Outside a stage the run's retry budget applies exactly as before.
func TestRetryLimitFor(t *testing.T) {
	run := newRun("run1", "p", "a")
	run.Spec.RetryOnErrorLimit = int32p(2)
	if got := retryLimitFor(run, member("a", "", burninv1alpha1.KindThermalSoak)); got != 2 {
		t.Errorf("unstaged test: retry limit %d, want the run's 2", got)
	}
	if got := retryLimitFor(run, member("a", "mix", burninv1alpha1.KindThermalSoak)); got != 0 {
		t.Errorf("stage member: retry limit %d, want 0", got)
	}
}

// The heat declaration survives a stage. A non-sustained member is cordoned in
// the same pass as a soak, and settles before it; neither may withdraw the
// declaration the soak needs, or the node's thermal watchdog drains the soak.
func TestStage_NonSustainedMemberKeepsTheSoaksHeatDeclaration(t *testing.T) {
	run := newRun("run1", "mixed", "spark-a")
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
			h.finishPod(pod, 0, measured, "Completed")
		}
	}
	h.reconcile("run1") // harvests host-health beside the running soak
	h.reconcile("run1")
	if live := h.podsByTest("run1"); live["health"]["spark-a"] || !live["soak"]["spark-a"] {
		t.Fatalf("live pods = %v, want only the soak", live)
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
		name: "a pair in a stage",
		p: stagePlan(member("a", "mix", burninv1alpha1.KindThermalSoak), member("ib", "mix", burninv1alpha1.KindIBWriteBW,
			func(s *burninv1alpha1.BurnInTestSpec) { s.Scope = burninv1alpha1.ScopePair })),
		want: "Pair scope",
	}, {
		name: "out of band",
		p: stagePlan(member("a", "mix", burninv1alpha1.KindThermalSoak), member("bmc", "mix", burninv1alpha1.KindHostHealth,
			func(s *burninv1alpha1.BurnInTestSpec) { s.Redfish = &burninv1alpha1.RedfishSpec{} })),
		want: "out-of-band",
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

// ONE JITTER DRAW PER STAGE. Every member's first pod on a node is due at the
// same instant, keyed on the stage, so the stage's loads start together. A
// draw per member would leave the first member running alone for up to the
// whole jitter bound.
func TestStage_MembersShareOneStartJitter(t *testing.T) {
	run := newRun("r", "mixed", "a")
	run.Annotations = map[string]string{loadShapingAnnotation(): `{"startJitterSeconds":120}`}
	h := newHarness(t,
		gb10Node("a"),
		stageSoak("soak", 600),
		healthTest("health"),
		profile("mixed", nil, false, staged("soak", "mix"), staged("health", "mix")),
		run,
	)
	h.reconcile("r") // pins the plan
	started := h.nowVal
	due := started.Add(startJitter(h.run("r"), "stage/mix", "a", 120*time.Second))
	if a, b := startJitter(h.run("r"), "soak", "a", 120*time.Second), startJitter(h.run("r"), "health", "a", 120*time.Second); a/time.Second == b/time.Second {
		t.Skip("the members' own keys hash to the same second; the fixture needs different names")
	}
	for step := 0; step <= 121; step++ {
		h.nowVal = started.Add(time.Duration(step) * time.Second)
		h.reconcile("r")
		live := h.podsByTest("r")
		if live["soak"]["a"] != live["health"]["a"] {
			t.Fatalf("t+%ds: live = %v — one member started without the other", step, live)
		}
		if launched := live["soak"]["a"]; launched != !h.nowVal.Before(due) {
			t.Fatalf("t+%ds: launched=%v, but the stage's one draw ends at t+%s", step, launched, due.Sub(started))
		}
	}
}

// A sibling's end does not move a member's eligibility: the stage became
// eligible once, together.
func TestEligibleSinceIgnoresTheStagesOwnMembers(t *testing.T) {
	run := newRun("r", "p", "a")
	start := metav1.NewTime(time.Unix(1000, 0))
	before, sibling := metav1.NewTime(time.Unix(1100, 0)), metav1.NewTime(time.Unix(1500, 0))
	run.Status.StartedAt = &start
	run.Status.Results = []burninv1alpha1.TestResult{
		{Name: "pre", FinishedAt: &before},
		{Name: "soak", FinishedAt: &sibling},
	}
	if got := eligibleSince(run, map[string]bool{"health": true, "soak": true}); !got.Equal(before.Time) {
		t.Errorf("eligible since %s, want the end of the test before the stage (%s)", got, before.Time)
	}
	if got := eligibleSince(run, map[string]bool{"health": true}); !got.Equal(sibling.Time) {
		t.Errorf("an unstaged test: eligible since %s, want the latest other end (%s)", got, sibling.Time)
	}
}

// SUMMED-REQUEST ADMISSION. The members' requests are added per resource and
// held against each target's allocatable before anything is touched.
func TestCheckStageFit(t *testing.T) {
	const gpu = corev1.ResourceName("example.com/gpu")
	wants := func(n int64) func(*burninv1alpha1.BurnInTestSpec) {
		return func(s *burninv1alpha1.BurnInTestSpec) {
			s.Runner = &burninv1alpha1.RunnerSpec{Image: "example.invalid/runner:test"}
			if n > 0 {
				q := *resource.NewQuantity(n, resource.DecimalSI)
				s.Resources = corev1.ResourceRequirements{Limits: corev1.ResourceList{gpu: q}}
			}
		}
	}
	node := func(name string, gpus int64) *corev1.Node {
		n := gb10Node(name)
		if gpus > 0 {
			n.Status.Allocatable = corev1.ResourceList{
				gpu:                *resource.NewQuantity(gpus, resource.DecimalSI),
				corev1.ResourceCPU: resource.MustParse("16"),
			}
		}
		return n
	}
	cases := []struct {
		name  string
		nodes []*corev1.Node
		tests []plannedTest
		want  string // "" fits
	}{
		{"four and four of eight", []*corev1.Node{node("a", 8), node("b", 8)},
			[]plannedTest{member("x", "mix", burninv1alpha1.KindCustom, wants(4)), member("y", "mix", burninv1alpha1.KindCustom, wants(4)),
				member("z", "mix", burninv1alpha1.KindCustom, wants(0))}, ""},
		{"eight and eight of eight", []*corev1.Node{node("a", 8), node("b", 8)},
			[]plannedTest{member("x", "mix", burninv1alpha1.KindCustom, wants(8)), member("y", "mix", burninv1alpha1.KindCustom, wants(8))},
			"example.com/gpu 16 requested together, 8 allocatable"},
		{"one target short", []*corev1.Node{node("a", 8), node("b", 4)},
			[]plannedTest{member("x", "mix", burninv1alpha1.KindCustom, wants(4)), member("y", "mix", burninv1alpha1.KindCustom, wants(4))},
			`stage "mix" does not fit node b`},
		{"a device the node does not have", []*corev1.Node{node("a", 0), node("b", 0)},
			[]plannedTest{member("x", "mix", burninv1alpha1.KindCustom, wants(1)), member("y", "mix", burninv1alpha1.KindCustom, wants(0))},
			"advertises none"},
		{"an unstaged test is not summed", []*corev1.Node{node("a", 8), node("b", 8)},
			[]plannedTest{member("x", "", burninv1alpha1.KindCustom, wants(8)), member("y", "", burninv1alpha1.KindCustom, wants(8))}, ""},
		// Nothing requested, so no node is read: the targets need not exist.
		{"nothing requested", nil,
			[]plannedTest{member("x", "mix", burninv1alpha1.KindCustom, wants(0)), member("y", "mix", burninv1alpha1.KindCustom, wants(0))}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			for _, n := range tc.nodes {
				objs = append(objs, n)
			}
			h := newHarness(t, objs...)
			err := h.r.checkStageFit(context.Background(), stagePlan(tc.tests...))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused a stage that fits: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			case tc.want != "" && !isConfigError(err):
				t.Fatalf("err = %v is not a config error, so the run would retry instead of being refused", err)
			}
		})
	}
}

// status.estimate costs a stage as its longest member, not the sum: the
// members hold the node at the same time.
func TestStatusEstimateCountsAStageOnce(t *testing.T) {
	run := withNodeCap(newRun("r", "p", "a", "b"), 2)
	p := stagePlan(
		member("burn", "mix", burninv1alpha1.KindThermalSoak, func(s *burninv1alpha1.BurnInTestSpec) { s.DurationSeconds = 3600 }),
		member("mem", "mix", burninv1alpha1.KindMemoryStress, func(s *burninv1alpha1.BurnInTestSpec) { s.DurationSeconds = 3600 }),
	)
	e := estimateFor(run, p)
	if e == nil {
		t.Fatal("no estimate")
	}
	if e.TotalSeconds != 3600 || e.NodeHours != "2.0" {
		t.Errorf("total %ds, node-hours %s; want 3600s and 2.0 (the stage counted once)", e.TotalSeconds, e.NodeHours)
	}
}

// A power-swing member skips the jitter only with the whole stage, and only
// while the run pins a rack-synchronised schedule. Otherwise it jitters with
// the stage: on its own exemption it would start ahead of the other members.
func TestStageJitterExempt(t *testing.T) {
	p := stagePlan(
		member("soak", "mix", burninv1alpha1.KindThermalSoak),
		member("swing", "mix", burninv1alpha1.KindPowerSwing),
		member("other", "solo", burninv1alpha1.KindThermalSoak),
		member("more", "solo", burninv1alpha1.KindMemoryStress),
	)
	run := newRun("r", "p", "a")
	if stageJitterExempt(run, p, "mix") {
		t.Error("no power-sync pinned, yet the stage with a power-swing member skips the jitter")
	}
	run.Annotations = map[string]string{powerSyncPinnedAnnotation(): `{"periodMs":60000,"dutyPct":50,"maxHighNodes":1}`}
	if !stageJitterExempt(run, p, "mix") {
		t.Error("power-sync pinned: the stage holding the synced swing must skip the jitter as a whole")
	}
	if stageJitterExempt(run, p, "solo") {
		t.Error("a stage with no power-swing member skipped the jitter")
	}
}
