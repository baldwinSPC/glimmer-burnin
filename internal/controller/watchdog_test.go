package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// ─── Fixtures ─────────────────────────────────────────────────────────────────

// longSoak is an UNSEGMENTED hour-long thermal soak: the case where a hang used
// to idle the hardware until the pod deadline.
func longSoak(name string) *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:            burninv1alpha1.KindThermalSoak,
			Scope:           burninv1alpha1.ScopeNode,
			DurationSeconds: 3600,
		},
	}
}

// snapshot is the CUDA soak engine's periodic snapshot, cut down to the
// counter the watchdog reads and one measurement.
func snapshot(seq string) string {
	return "snapshot_seq=" + seq + "\nsoak_seconds=60\npeak_temp_c=70.0\n"
}

func (h *harness) advance(d time.Duration) { h.nowVal = h.nowVal.Add(d) }

// podGone reports whether a pod no longer exists.
func (h *harness) podGone(pod *corev1.Pod) bool {
	h.t.Helper()
	var got corev1.Pod
	err := h.c.Get(context.Background(), types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &got)
	return apierrors.IsNotFound(err)
}

// startedSoakPod launches attempt 1 of run1, starts it and gives it a log.
func (h *harness) startedSoakPod(stdout string) *corev1.Pod {
	h.t.Helper()
	pod := h.awaitSegmentPod("run1", 1)
	h.startPod(pod)
	h.logs[pod.Name] = stdout
	h.reconcile("run1")
	return pod
}

func singleResult(t *testing.T, h *harness) *burninv1alpha1.TestResult {
	t.Helper()
	return soakResult(t, h.run("run1"))
}

// ─── The watchdog ─────────────────────────────────────────────────────────────

// The case the issue is about. A runner whose snapshot counter stops is an
// Error once the bound has passed — not at the pod deadline an hour later, and
// never a Fail — and its pod is destroyed so the hardware stops idling.
func TestWatchdog_AHeartbeatThatStopsIsAnErrorAndThePodIsStopped(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		longSoak("soak"),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	pod := h.startedSoakPod(snapshot("1"))

	h.advance(10 * time.Minute)
	h.reconcile("run1")
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("settled %q after 10 minutes of a 15-minute bound: %s", res.Phase, res.Message)
	}

	h.advance(6 * time.Minute)
	h.reconcile("run1")

	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error — a hang is not a measurement: %s", res.Phase, res.Message)
	}
	if !strings.HasPrefix(res.Message, "HeartbeatLost:") || !strings.Contains(res.Message, "snapshotSeq=1") {
		t.Errorf("message does not name the cause and the last heartbeat: %q", res.Message)
	}
	if !h.podGone(pod) {
		t.Error("the hung pod was left running on the hardware")
	}
	if run := h.run("run1"); run.Status.Failed != 0 {
		t.Errorf("a hang was counted as a hardware failure: failed=%d", run.Status.Failed)
	}
}

// A heartbeat that keeps moving is never judged, however long the run.
func TestWatchdog_AnAdvancingHeartbeatIsNeverJudged(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		longSoak("soak"),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	pod := h.startedSoakPod(snapshot("1"))
	for i := 2; i <= 6; i++ {
		h.advance(10 * time.Minute)
		h.logs[pod.Name] = snapshot(string(rune('0' + i)))
		h.reconcile("run1")
	}
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("a soak whose heartbeat advanced every 10 minutes settled %q: %s", res.Phase, res.Message)
	}
	if h.podGone(pod) {
		t.Error("a healthy pod was destroyed")
	}
}

// A runner that never prints a heartbeat is never armed, and so never judged:
// silence from a runner that does not heartbeat is not a hang.
func TestWatchdog_ARunnerWithoutAHeartbeatIsNeverJudged(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		longSoak("soak"),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	pod := h.startedSoakPod("soak_seconds=60\npeak_temp_c=70.0\n")
	for i := 0; i < 6; i++ {
		h.advance(10 * time.Minute)
		h.reconcile("run1")
	}
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("a runner with no heartbeat was judged %q: %s", res.Phase, res.Message)
	}
	if h.podGone(pod) {
		t.Error("a pod was destroyed by a watchdog that was never armed")
	}
}

// heartbeatTimeoutSeconds: 0 is the off switch.
func TestWatchdog_ZeroTurnsItOff(t *testing.T) {
	bt := longSoak("soak")
	bt.Spec.HeartbeatTimeoutSeconds = int32p(0)
	h := newHarness(t,
		gb10Node("spark-a"),
		bt,
		profile("acceptance", nil, false, testRef("soak")),
		noRunDeadline(newRun("run1", "acceptance", "spark-a")),
	)
	h.startedSoakPod(snapshot("1"))
	h.advance(2 * time.Hour)
	h.reconcile("run1")
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("a disabled watchdog settled the test %q: %s", res.Phase, res.Message)
	}
}

// The watchdog's state is in memory. A manager restart loses it, and that may
// only ever DELAY a verdict: the new manager re-arms from its first read and
// must see a whole bound of no progress itself before it fires.
func TestWatchdog_AManagerRestartDelaysButNeverHastensIt(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		longSoak("soak"),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.startedSoakPod(snapshot("1"))
	h.advance(10 * time.Minute)
	h.reconcile("run1")

	h.r = h.newReconciler() // the manager restarts; the watchdog forgets
	h.advance(10 * time.Minute)
	h.reconcile("run1") // 20 minutes stalled, but this manager has seen 0
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("a restarted manager fired on a stall it had not watched for a whole bound: %s", res.Message)
	}
	h.advance(16 * time.Minute)
	h.reconcile("run1")
	if res := singleResult(t, h); res.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q after a full bound watched by the new manager, want Error", res.Phase)
	}
}

// A node that stops answering is exactly the one whose log cannot be read, and
// that must not hide a hang forever.
func TestWatchdog_AnUnreadableLogCannotHideAStall(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		longSoak("soak"),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.startedSoakPod(snapshot("1"))
	h.r.PodLogs = func(context.Context, string, string) (string, error) {
		return "", errors.New("dial tcp: i/o timeout")
	}
	h.advance(16 * time.Minute)
	h.reconcile("run1")
	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunError || !strings.Contains(res.Message, "could not be read") {
		t.Fatalf("phase = %q, message %q — want an Error saying the log could not be read", res.Phase, res.Message)
	}
}

// A soak's log outgrows the harvest window within minutes, and from then on
// every read comes back as the tail plus ErrLogTruncated. That tail is where
// the latest heartbeat is, so an advancing heartbeat in a long log must never
// be judged — and a stalled one still must be.
func TestWatchdog_ALogLongerThanTheHarvestWindowIsStillRead(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		longSoak("soak"),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	pod := h.startedSoakPod(snapshot("1"))
	seq := 1
	h.r.PodLogs = func(context.Context, string, string) (string, error) {
		return snapshot(string(rune('0' + seq))), ErrLogTruncated
	}
	for seq = 2; seq <= 6; seq++ {
		h.advance(10 * time.Minute)
		h.reconcile("run1")
	}
	if res := singleResult(t, h); res.Phase.IsTerminal() {
		t.Fatalf("a soak whose heartbeat advanced in a long (truncated) log settled %q: %s", res.Phase, res.Message)
	}
	if h.podGone(pod) {
		t.Fatal("a healthy pod with a long log was destroyed")
	}

	// The same long log with the heartbeat standing still is still a hang.
	seq = 6
	h.advance(16 * time.Minute)
	h.reconcile("run1")
	h.advance(16 * time.Minute)
	h.reconcile("run1")
	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunError || !strings.HasPrefix(res.Message, "HeartbeatLost:") {
		t.Fatalf("phase = %q, message %q — a stalled heartbeat in a long log must still be HeartbeatLost", res.Phase, res.Message)
	}
	if strings.Contains(res.Message, "could not be read") {
		t.Errorf("a truncated log was reported as unreadable: %q", res.Message)
	}
}

// At Pair scope the heartbeat is the client's, and a hang takes both ends down:
// a pair is one unit.
func TestWatchdog_APairClientThatStopsTakesDownBothEnds(t *testing.T) {
	h := newPairHarness(t)
	server, client := runPairToStart(h)
	h.startPod(client)
	h.logs[client.Name] = "heartbeat_seq=1\n"
	h.reconcile("run1")

	h.advance(16 * time.Minute)
	h.reconcile("run1")

	res := soakResult(t, h.run("run1"))
	if res.Phase != burninv1alpha1.RunError || !strings.HasPrefix(res.Message, "HeartbeatLost:") {
		t.Fatalf("phase = %q, message %q — want a HeartbeatLost Error", res.Phase, res.Message)
	}
	if !h.podGone(server) || !h.podGone(client) {
		t.Error("a hung pair left an end running")
	}
}

func TestHeartbeatTimeout(t *testing.T) {
	cases := []struct {
		set  *int32
		want time.Duration
	}{
		{nil, burninplan.DefaultHeartbeatTimeout},
		{int32p(0), 0},
		{int32p(-5), 0},
		{int32p(10), burninplan.MinHeartbeatTimeout}, // rounded up, never down
		{int32p(120), 2 * time.Minute},
	}
	for _, c := range cases {
		spec := burninv1alpha1.BurnInTestSpec{HeartbeatTimeoutSeconds: c.set}
		if got := heartbeatTimeout(&spec); got != c.want {
			t.Errorf("heartbeatTimeout(%v) = %s, want %s", c.set, got, c.want)
		}
	}
}

func TestInterruptionCause(t *testing.T) {
	cases := map[string]string{
		"HeartbeatLost: the runner's heartbeat ...":                     "HeartbeatLost",
		"PodVanished: this attempt's pod was deleted ...":               "PodVanished",
		"PodInterrupted: ... [DisruptionTarget: EvictionByEvictionAPI]": "PodInterrupted",
		"runner terminated abnormally (exit 137)":                       "",
		"the runner mentioned HeartbeatLost: in passing":                "",
	}
	for msg, want := range cases {
		if got := interruptionCause(msg); got != want {
			t.Errorf("interruptionCause(%q) = %q, want %q", msg, got, want)
		}
	}
}

// ─── Interruptions and continuity ─────────────────────────────────────────────

// hangSegment launches a segment, lets it heartbeat once and then stall past
// the bound, so the watchdog records it as an interruption.
func (h *harness) hangSegment(attempt int) {
	h.t.Helper()
	pod := h.awaitSegmentPod("run1", attempt)
	h.startPod(pod)
	h.logs[pod.Name] = snapshot("1")
	h.reconcile("run1")
	h.advance(16 * time.Minute)
	h.reconcile("run1")
}

func interruptibleSoak(budget *int32) *burninv1alpha1.BurnInTest {
	bt := soakTest("soak", 2700, 900)
	bt.Spec.Soak.MaxInterruptions = budget
	return bt
}

// The fix for the week-long soak ended by its fourth drain: an interruption is
// paid for from its own budget, the soak resumes at the same segment, and the
// error budget is untouched.
func TestInterruptions_AHungSegmentResumesFromTheInterruptionBudget(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		interruptibleSoak(int32p(2)),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"), // retryOnErrorLimit 0
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	h.hangSegment(2)

	res := singleResult(t, h)
	if res.Phase.IsTerminal() {
		t.Fatalf("an interruption covered by the budget settled the soak %q: %s", res.Phase, res.Message)
	}
	if res.ErrorRetries != 0 {
		t.Errorf("errorRetries = %d, want 0 — the interruption budget pays, not the error budget", res.ErrorRetries)
	}
	if res.SegmentsCompleted != 1 {
		t.Errorf("segmentsCompleted = %d, want 1 — the hung segment measured nothing", res.SegmentsCompleted)
	}

	h.burnSegment("run1", 3, 0, cleanSegment())
	h.burnSegment("run1", 4, 0, cleanSegment())
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("run phase = %q, want Passed: %+v", run.Status.Phase, run.Status.Results)
	}
	res = soakResult(t, run)
	if got := res.AggregatedMetrics["elapsedS"]; got != "2700" {
		t.Errorf("aggregate elapsedS = %q, want 2700 — three clean windows, the hung one not among them", got)
	}
	c := res.Continuity
	if c == nil || c.Interruptions != 1 || !strings.HasPrefix(c.LastInterruption, "HeartbeatLost:") {
		t.Fatalf("continuity = %+v, want one HeartbeatLost interruption recorded", c)
	}
}

// Without a budget nothing changes: an interruption is an Error like any
// other, and with no retries left it ends the soak — but it is still recorded.
func TestInterruptions_WithoutABudgetAnInterruptionSpendsTheErrorBudget(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		interruptibleSoak(nil),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	h.hangSegment(2)

	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error with no interruption budget and no retries", res.Phase)
	}
	if res.Continuity == nil || res.Continuity.Interruptions != 1 {
		t.Errorf("continuity = %+v, want the interruption recorded even when it ended the soak", res.Continuity)
	}
}

// Once the budget is spent an interruption draws on the error budget, so the
// two together still bound the soak.
func TestInterruptions_ASpentBudgetFallsBackToTheErrorBudget(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		interruptibleSoak(int32p(1)),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	h.hangSegment(2)
	h.hangSegment(3)

	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error once a one-interruption budget is spent and no retries remain", res.Phase)
	}
	if res.Continuity.Interruptions != 2 {
		t.Errorf("interruptions = %d, want 2", res.Continuity.Interruptions)
	}
}

// An Error that is NOT an interruption — the runner itself died — is never
// paid for from the interruption budget: it says the measurement went wrong.
func TestInterruptions_ARunnerErrorIsNotAnInterruption(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		interruptibleSoak(int32p(5)),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.burnSegment("run1", 1, 0, cleanSegment())
	h.burnSegment("run1", 2, 137, thermalSegmentStdout("450", "70.0", "82.0", "0"))

	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error — a runner exit 137 is the error budget's, which is empty", res.Phase)
	}
	if res.Continuity != nil && res.Continuity.Interruptions != 0 {
		t.Errorf("interruptions = %d, want 0", res.Continuity.Interruptions)
	}
}

// The gap between segments is recorded, so a soak that passed with a
// half-hour outage in the middle says so.
func TestContinuity_RecordsTheLongestGapAndTheLoadDuty(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 2700, 900),
		profile("acceptance", nil, false, testRef("soak")),
		newRun("run1", "acceptance", "spark-a"),
	)
	burn := func(attempt int) {
		pod := h.awaitSegmentPod("run1", attempt)
		h.startPod(pod)
		h.reconcile("run1")
		h.advance(15 * time.Minute)
		h.finishPod(pod, 0, cleanSegment(), "Completed")
		h.reconcile("run1")
	}
	burn(1)
	h.advance(30 * time.Minute) // segment 2 waits half an hour to start
	burn(2)
	burn(3)

	c := singleResult(t, h).Continuity
	if c == nil {
		t.Fatal("no continuity recorded for a segmented soak")
	}
	if c.MaxLoadGapSeconds != 1800 {
		t.Errorf("maxLoadGapSeconds = %d, want 1800", c.MaxLoadGapSeconds)
	}
	if c.LoadSeconds != 2700 {
		t.Errorf("loadSeconds = %d, want 2700", c.LoadSeconds)
	}
	// 2700 s of load over 4500 s of wall clock.
	if c.LoadDutyPct != "60.0" {
		t.Errorf("loadDutyPct = %q, want 60.0", c.LoadDutyPct)
	}
}

func TestContinuity_IsNilForAnUnsegmentedTest(t *testing.T) {
	res := &burninv1alpha1.TestResult{}
	start := metav1.NewTime(time.Unix(1750000000, 0))
	recordContinuity(res, &burninv1alpha1.TestAttempt{StartedAt: &start}, metav1.NewTime(start.Add(time.Hour)))
	if res.Continuity != nil {
		t.Errorf("an unsegmented result grew a continuity block: %+v", res.Continuity)
	}
}

// At Group scope the heartbeat is the root's, and a hang takes every rank down:
// a collective is one unit.
func TestWatchdog_AGroupRootThatStopsTakesDownEveryRank(t *testing.T) {
	nodes := []string{"spark-a", "spark-b", "spark-c"}
	h := newHarness(t,
		gb10Node(nodes[0]), gb10Node(nodes[1]), gb10Node(nodes[2]),
		groupTest("nccl-group"),
		profile("acceptance", nil, false, testRef("nccl-group")),
		groupRun("run1", "acceptance", nodes...),
	)
	h.startGroup("run1", len(nodes))
	root := h.rankPod("run1", groupRootRank)
	h.logs[root.Name] = "heartbeat_seq=1\n"
	h.advance(4 * time.Minute) // the next read is due; it arms the watchdog
	h.reconcile("run1")

	h.advance(16 * time.Minute)
	h.reconcile("run1")

	res := soakResult(t, h.run("run1"))
	if res.Phase != burninv1alpha1.RunError || !strings.HasPrefix(res.Message, "HeartbeatLost:") {
		t.Fatalf("phase = %q, message %q — want a HeartbeatLost Error", res.Phase, res.Message)
	}
	if live := h.livePods("run1"); len(live) != 0 {
		t.Errorf("%d rank(s) of a hung collective were left running", len(live))
	}
}

// The gap is gateable: a profile that refuses a soak with a half-hour hole in
// it gets a Fail, through the same end-of-soak gate as any measurement.
func TestContinuity_TheGapIsAGateableMetric(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", 1800, 900,
			burninv1alpha1.Threshold{Metric: "maxLoadGapS", Comparison: burninv1alpha1.LTE, Value: "600"},
			burninv1alpha1.Threshold{Metric: "loadDutyPct", Comparison: burninv1alpha1.GTE, Value: "10"}),
		profile("acceptance", nil, false, testRef("soak")),
		noRunDeadline(newRun("run1", "acceptance", "spark-a")),
	)
	burn := func(attempt int) {
		pod := h.awaitSegmentPod("run1", attempt)
		h.startPod(pod)
		h.reconcile("run1")
		h.advance(15 * time.Minute)
		h.finishPod(pod, 0, cleanSegment(), "Completed")
		h.reconcile("run1")
	}
	burn(1)
	h.advance(30 * time.Minute)
	burn(2)
	h.reconcileUntilSettled("run1")

	res := singleResult(t, h)
	if res.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed on maxLoadGapS 1800 > 600: %s", res.Phase, res.Message)
	}
	if got := res.Metrics["maxLoadGapS"]; got != "1800" {
		t.Errorf("published maxLoadGapS = %q, want 1800", got)
	}
	if got := res.Metrics["loadDutyPct"]; got != "50.0" {
		t.Errorf("published loadDutyPct = %q, want 50.0", got)
	}
	if len(res.Violations) != 1 || res.Violations[0].Metric != "maxLoadGapS" {
		t.Errorf("violations = %+v, want the gap alone", res.Violations)
	}
}
