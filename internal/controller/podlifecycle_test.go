package controller

import (
	"context"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// ─── #617: a pod deleted from outside ─────────────────────────────────────────

// A pod whose attempt is open and which is then gone was taken by something
// else. It used to be re-created under the same attempt, so a soak restarted
// from zero with no Error, no retry budget spent and its original StartedAt.
func TestLifecycle_AVanishedPodIsAnErrorThatSpendsTheRetryBudget(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withRetryLimit(newRun("run1", "acceptance", "spark-a"), 1),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1") // opens attempt 1
	if err := h.c.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	h.reconcile("run1")

	res := resultFor(h.run("run1"), "fp4", "spark-a")
	if res == nil || len(res.Attempts) == 0 {
		t.Fatal("no attempt recorded for the vanished pod")
	}
	first := res.Attempts[0]
	if first.Phase != burninv1alpha1.RunError || !strings.Contains(first.Message, "PodVanished") {
		t.Errorf("attempt 1 = %s %q, want Error naming PodVanished", first.Phase, first.Message)
	}
	if res.ErrorRetries != 1 {
		t.Errorf("errorRetries = %d, want 1", res.ErrorRetries)
	}
	// The retry is a NEW attempt with a new pod, not the old pod re-minted.
	h.reconcile("run1")
	if p := h.pods("run1")["spark-a"]; p == nil || p.Labels[labelAttempt()] != "2" {
		t.Errorf("the retry should run as attempt 2, got %v", p)
	}
}

// A pod the run has created but never seen start has no open attempt, so its
// disappearance is indistinguishable from the informer not having caught up
// with the create. That case stays a plain (re)launch; only an OPENED attempt
// is evidence that something took the pod.
func TestLifecycle_APodNeverSeenStartedIsNotCalledVanished(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	if err := h.c.Delete(context.Background(), h.pods("run1")["spark-a"]); err != nil {
		t.Fatal(err)
	}
	h.reconcile("run1")
	if res := resultFor(h.run("run1"), "fp4", "spark-a"); res != nil && len(res.Attempts) > 0 {
		t.Errorf("an attempt was recorded for a pod nobody saw start: %+v", res.Attempts)
	}
}

// A lagging informer must not be read as a deletion: the uncached reader is
// asked before the attempt is closed.
func TestLifecycle_ALaggingCacheIsNotAVanishedPod(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")

	h.r.APIReader = h.c
	h.r.Client = &podBlindCache{Client: h.c}
	h.reconcile("run1")

	res := resultFor(h.run("run1"), "fp4", "spark-a")
	if res == nil || len(res.Attempts) != 1 || res.Attempts[0].Phase.IsTerminal() {
		t.Fatalf("a cache that has not seen the pod closed the attempt: %+v", res)
	}
}

// podBlindCache is an informer that has not observed any pod yet.
type podBlindCache struct{ client.Client }

func (c *podBlindCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		return apierrors.NewNotFound(corev1.Resource("pods"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// A pod carrying a deletion timestamp is on its way out. Whatever it reports
// next is a runner being SIGTERMed, so the attempt is closed as an Error now,
// with the reason the deleter gave.
func TestLifecycle_APodBeingDeletedFromOutsideIsAnInterruption(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		withRetryLimit(newRun("run1", "acceptance", "spark-a"), 1),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	h.startPod(pod)
	h.reconcile("run1")

	// A finalizer keeps the object visible after Delete, which is the window a
	// real pod spends in its termination grace period.
	pod.Finalizers = append(pod.Finalizers, "test.example/hold")
	if err := h.c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue,
		Reason: "EvictionByEvictionAPI", Message: "Eviction API: evicting",
	})
	if err := h.c.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if err := h.c.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	h.reconcile("run1")

	res := resultFor(h.run("run1"), "fp4", "spark-a")
	if res == nil || len(res.Attempts) == 0 {
		t.Fatal("no attempt recorded")
	}
	a := res.Attempts[0]
	if a.Phase != burninv1alpha1.RunError || !strings.Contains(a.Message, "PodInterrupted") {
		t.Errorf("attempt 1 = %s %q, want Error naming PodInterrupted", a.Phase, a.Message)
	}
	if !strings.Contains(a.Message, "EvictionByEvictionAPI") {
		t.Errorf("the eviction reason was not recorded: %q", a.Message)
	}
	if res.ErrorRetries != 1 {
		t.Errorf("errorRetries = %d, want 1", res.ErrorRetries)
	}
}

func TestLifecycle_InterruptedByDeletion(t *testing.T) {
	now := metav1.Now()
	grace := int64(30)
	requested := now.Add(-30e9)
	finished := func(at metav1.Time) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now, DeletionGracePeriodSeconds: &grace},
			Status: corev1.PodStatus{
				Phase: corev1.PodSucceeded,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "runner",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: at}},
				}},
			},
		}
	}
	cases := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{"no deletion", &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}, false},
		{"running while deleted", &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}, true},
		{"finished before the delete was requested", finished(metav1.NewTime(requested.Add(-1e9))), false},
		{"finished after the delete was requested", finished(metav1.NewTime(requested.Add(1e9))), true},
		{"finished at an unknown time", finished(metav1.Time{}), true},
	}
	for _, c := range cases {
		if got := interruptedByDeletion(c.pod); got != c.want {
			t.Errorf("%s: interruptedByDeletion = %v, want %v", c.name, got, c.want)
		}
	}
}

// ─── #627: pod names across nodes ─────────────────────────────────────────────

// A pod found under this execution's name but placed on another node is some
// other execution's pod. Its result must not be recorded as this node's.
func TestLifecycle_APodForAnotherNodeIsNeverHarvested(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	run := h.run("run1")

	// Squat on spark-a's attempt-1 name with a pod that says spark-b, finished
	// and passing: exactly what a hash collision would hand the harvest.
	name := podName(run, 0, "spark-a", 1)
	squatter := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "burnin", Name: name,
			Labels: map[string]string{labelRun(): "run1", labelNode(): "spark-b", labelAttempt(): "1"},
		},
		Spec: corev1.PodSpec{NodeSelector: map[string]string{corev1.LabelHostname: "spark-b"}},
	}
	if err := h.c.Create(context.Background(), squatter); err != nil {
		t.Fatal(err)
	}
	squatter.Status.Phase = corev1.PodSucceeded
	if err := h.c.Status().Update(context.Background(), squatter); err != nil {
		t.Fatal(err)
	}
	h.logs[name] = "FP4_GEMM_PASS\ntflops=900\n"
	h.reconcile("run1")

	res := resultFor(h.run("run1"), "fp4", "spark-a")
	if res == nil || len(res.Attempts) == 0 {
		t.Fatal("no attempt recorded")
	}
	a := res.Attempts[0]
	if a.Phase == burninv1alpha1.RunPassed || !strings.Contains(a.Message, "collision") {
		t.Errorf("attempt 1 = %s %q: another node's pod was read as this node's result", a.Phase, a.Message)
	}
	if a.PodName == name {
		t.Errorf("the attempt names the other execution's pod %s as its own", name)
	}
}

// New runs carry a 64-bit name hash; a run pinned before carries 32 bits and
// keeps it, so it still finds the pods it already created.
func TestLifecycle_PodNameHashWidthIsPinnedPerRun(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: types.UID("u")}}
	legacy := podName(run, 0, "spark-a", 1)
	if err := pinPlan(run, &plan{}); err != nil {
		t.Fatal(err)
	}
	wide := podName(run, 0, "spark-a", 1)

	hashOf := func(name string) string { return name[strings.LastIndex(name, "-")+1:] }
	if n := len(hashOf(legacy)); n != 8 {
		t.Errorf("a run pinned before the change has a %d-hex hash, want 8 — its in-flight pods would look vanished", n)
	}
	if n := len(hashOf(wide)); n != 16 {
		t.Errorf("a newly pinned run has a %d-hex hash, want 16", n)
	}
	if !strings.HasPrefix(hashOf(wide), hashOf(legacy)) {
		t.Errorf("the wide hash should extend the narrow one: %s vs %s", wide, legacy)
	}
}

// ─── #765: harvested segment pods ─────────────────────────────────────────────

// A soak deletes each passing segment's pod once status no longer lists its
// attempt, and keeps everything status still shows: the first attempt, the
// last keptPassingSegments passing ones, and every non-passing one.
func TestLifecycle_HarvestedSegmentPodsAreReapedPastTheKeptWindow(t *testing.T) {
	segments := keptPassingSegments + 4
	h := newHarness(t,
		gb10Node("spark-a"),
		soakTest("soak", int32(900*segments), 900),
		profile("acceptance", nil, false, testRef("soak")),
		withRetryLimit(newRun("run1", "acceptance", "spark-a"), 1),
	)

	h.burnSegment("run1", 1, 0, cleanSegment())
	// Attempt 2 errors: a non-passing pod, which must be kept for its logs.
	h.burnSegment("run1", 2, 137, "")
	for a := 3; a <= segments+1; a++ {
		h.burnSegment("run1", a, 0, cleanSegment())
	}
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	res := soakResult(t, run)
	if res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("soak = %s %q, want Passed", res.Phase, res.Message)
	}
	listed := map[string]bool{}
	for _, a := range res.Attempts {
		listed[a.PodName] = true
	}
	remaining := map[string]bool{}
	for _, pod := range h.allPods("run1") {
		remaining[pod.Name] = true
	}
	for name := range listed {
		if !remaining[name] {
			t.Errorf("pod %s backs an attempt status still lists, and was deleted", name)
		}
	}
	for name := range remaining {
		if !listed[name] {
			t.Errorf("pod %s backs no attempt status lists, and was kept", name)
		}
	}
	if h.attemptPod("run1", 2) == nil {
		t.Error("the errored segment's pod was deleted — its logs are the only account of the Error")
	}
	if res.TruncatedAttempts == 0 || len(remaining) >= segments+1 {
		t.Errorf("nothing was reaped: %d pods for %d attempts (truncated %d)", len(remaining), segments+1, res.TruncatedAttempts)
	}
}

// ─── #627 and #765 at Pair and Group scope ────────────────────────────────────

// squat creates a finished, passing pod under an execution's name but labelled
// and placed for another node — what a hash collision would hand the harvest.
func squat(t *testing.T, h *harness, name, onNode string, extra map[string]string, stdout string) {
	t.Helper()
	labels := map[string]string{labelRun(): "run1", labelNode(): onNode, labelAttempt(): "1"}
	for k, v := range extra {
		labels[k] = v
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name, Labels: labels},
		Spec:       corev1.PodSpec{NodeSelector: map[string]string{corev1.LabelHostname: onNode}},
	}
	if err := h.c.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodSucceeded
	if err := h.c.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	h.logs[name] = stdout
}

func assertCollisionError(t *testing.T, res *burninv1alpha1.TestResult, planned, found string) {
	t.Helper()
	if res == nil || len(res.Attempts) == 0 {
		t.Fatal("no attempt recorded")
	}
	a := res.Attempts[0]
	if a.Phase != burninv1alpha1.RunError || !strings.Contains(a.Message, "collision") {
		t.Fatalf("attempt 1 = %s %q: another node's pod was read as this execution's", a.Phase, a.Message)
	}
	if !strings.Contains(a.Message, `"`+planned+`"`) || !strings.Contains(a.Message, `"`+found+`"`) {
		t.Errorf("the Error should name both the planned node %s and the pod's node %s: %q", planned, found, a.Message)
	}
}

func TestLifecycle_APairEndPlacedForAnotherNodeIsNeverHarvested(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		pairTest("link"),
		profile("acceptance", nil, false, testRef("link")),
		pairRun("run1", "acceptance", "spark-a", "spark-b"),
	)
	h.reconcile("run1")
	run := h.run("run1")
	squat(t, h, podNameForRole(run, 0, "spark-b", 1, pairRoleClient), "spark-c",
		map[string]string{labelPairRole(): pairRoleClient}, ibClientStdout)
	squat(t, h, podNameForRole(run, 0, "spark-a", 1, pairRoleServer), "spark-a",
		map[string]string{labelPairRole(): pairRoleServer}, ibServerStdout)
	h.reconcile("run1")

	assertCollisionError(t, resultFor(h.run("run1"), "link", "spark-a"), "spark-b", "spark-c")
}

func TestLifecycle_AGroupRankPlacedForAnotherNodeIsNeverHarvested(t *testing.T) {
	nodes := []string{"spark-a", "spark-b", "spark-c"}
	h := newHarness(t,
		gb10Node(nodes[0]), gb10Node(nodes[1]), gb10Node(nodes[2]),
		groupTest("nccl-group"),
		profile("acceptance", nil, false, testRef("nccl-group")),
		groupRun("run1", "acceptance", nodes...),
	)
	h.reconcile("run1")
	run := h.run("run1")
	for rank, node := range nodes {
		on := node
		if rank == 2 {
			on = "spark-z"
		}
		out := ncclWorkerStdout
		if rank == 0 {
			out = ncclRootStdout
		}
		squat(t, h, podNameForRole(run, 0, node, 1, groupRole(rank)), on,
			map[string]string{labelRank(): strconv.Itoa(rank)}, out)
	}
	h.reconcile("run1")

	assertCollisionError(t, resultFor(h.run("run1"), "nccl-group", "spark-a"), "spark-c", "spark-z")
}

// assertPodsMatchListedAttempts checks #765's rule for a multi-pod unit: every
// pod left belongs to an attempt status lists, every listed attempt still has
// all of its pods, and something was actually reaped.
func assertPodsMatchListedAttempts(t *testing.T, h *harness, res *burninv1alpha1.TestResult, podsPerAttempt, attempts int) {
	t.Helper()
	listed := map[string]bool{}
	for _, a := range res.Attempts {
		listed[strconv.Itoa(int(a.Attempt))] = true
	}
	perAttempt := map[string]int{}
	for _, pod := range h.allPods("run1") {
		perAttempt[pod.Labels[labelAttempt()]]++
	}
	for a := range listed {
		if perAttempt[a] != podsPerAttempt {
			t.Errorf("attempt %s is listed in status but has %d of its %d pods", a, perAttempt[a], podsPerAttempt)
		}
	}
	for a, n := range perAttempt {
		if !listed[a] {
			t.Errorf("attempt %s is no longer listed but %d of its pods were kept", a, n)
		}
	}
	if res.TruncatedAttempts == 0 || len(perAttempt) >= attempts {
		t.Errorf("nothing was reaped: pods for %d of %d attempts (truncated %d)", len(perAttempt), attempts, res.TruncatedAttempts)
	}
}

func TestLifecycle_PairSegmentPodsAreReapedPastTheKeptWindow(t *testing.T) {
	segments := keptPassingSegments + 3
	bt := pairTest("link")
	// Segmenting needs a kind that sustains load for its window (#792):
	// fabric-soak is the Pair one.
	bt.Spec.Kind = burninv1alpha1.KindFabricSoak
	bt.Spec.DurationSeconds = int32(900 * segments)
	bt.Spec.Soak = &burninv1alpha1.SoakSpec{SegmentSeconds: 900}
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		bt,
		profile("acceptance", nil, false, testRef("link")),
		pairRun("run1", "acceptance", "spark-a", "spark-b"),
	)
	h.reconcile("run1")
	for a := 1; a <= segments; a++ {
		h.reconcile("run1")
		server := h.podWith("run1", a, labelPairRole(), pairRoleServer)
		if server == nil {
			t.Fatalf("segment %d: no server pod (result %+v)", a, h.run("run1").Status.Results)
		}
		h.readyPod(server)
		h.reconcile("run1")
		client := h.podWith("run1", a, labelPairRole(), pairRoleClient)
		if client == nil {
			t.Fatalf("segment %d: no client pod", a)
		}
		h.startPod(client)
		h.finishPod(client, 0, ibClientStdout+"elapsed_s=900\n", "Completed")
		h.finishPod(server, 0, ibServerStdout, "Completed")
		h.reconcile("run1")
	}
	h.reconcileUntilSettled("run1")

	res := resultFor(h.run("run1"), "link", "spark-a")
	if res == nil || res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("pair soak = %+v, want Passed", res)
	}
	assertPodsMatchListedAttempts(t, h, res, 2, segments)
}

func TestLifecycle_GroupSegmentPodsAreReapedPastTheKeptWindow(t *testing.T) {
	segments := keptPassingSegments + 3
	nodes := []string{"spark-a", "spark-b", "spark-c"}
	bt := groupTest("nccl-group")
	// Segmenting needs a kind that sustains load for its window (#792); the
	// reaping under test does not depend on which one, and the runner image
	// is explicit, so power-swing stands in at Group scope, in pulse mode, the
	// one that meets at the group's start barrier.
	bt.Spec.Kind = burninv1alpha1.KindPowerSwing
	bt.Spec.Runner.Env = append(bt.Spec.Runner.Env, corev1.EnvVar{Name: "BURNIN_POWER_SWING_MODE", Value: "pulse"})
	bt.Spec.DurationSeconds = int32(900 * segments)
	bt.Spec.Soak = &burninv1alpha1.SoakSpec{SegmentSeconds: 900}
	// A Group pulse steps every node at once, so the run declares the budget
	// that step may draw and each node its draw (rackpulse.go).
	var targets []client.Object
	for _, n := range nodes {
		node := gb10Node(n)
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[rackPulseNodeWattsAnnotation()] = "1000"
		targets = append(targets, node)
	}
	run := groupRun("run1", "acceptance", nodes...)
	if run.Annotations == nil {
		run.Annotations = map[string]string{}
	}
	run.Annotations[rackPulseBudgetAnnotation()] = "10000"
	h := newHarness(t, append(targets,
		bt,
		profile("acceptance", nil, false, testRef("nccl-group")),
		run,
	)...)
	h.reconcile("run1")
	for a := 1; a <= segments; a++ {
		h.reconcile("run1")
		root := h.podWith("run1", a, labelRank(), strconv.Itoa(groupRootRank))
		if root == nil {
			t.Fatalf("segment %d: no root pod (result %+v)", a, h.run("run1").Status.Results)
		}
		h.readyPod(root)
		h.reconcile("run1")
		for rank := 1; rank < len(nodes); rank++ {
			pod := h.podWith("run1", a, labelRank(), strconv.Itoa(rank))
			if pod == nil {
				t.Fatalf("segment %d: rank %d was never created", a, rank)
			}
			h.startPod(pod)
			h.finishPod(pod, 0, ncclWorkerStdout, "Completed")
		}
		h.finishPod(root, 0, ncclRootStdout+"elapsed_s=900\n", "Completed")
		h.reconcile("run1")
	}
	h.reconcileUntilSettled("run1")

	res := resultFor(h.run("run1"), "nccl-group", "spark-a")
	if res == nil || res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("group soak = %+v, want Passed", res)
	}
	assertPodsMatchListedAttempts(t, h, res, len(nodes), segments)
}

// podWith finds one attempt's pod by a role label, comparing the attempt
// NUMERICALLY: pairPod and rankPod order attempts as strings, so "9" outranks
// "10", and a soak runs past attempt 9.
func (h *harness) podWith(runName string, attempt int, key, value string) *corev1.Pod {
	h.t.Helper()
	for _, pod := range h.allPods(runName) {
		if pod.Labels[labelAttempt()] == strconv.Itoa(attempt) && pod.Labels[key] == value {
			return pod
		}
	}
	return nil
}
