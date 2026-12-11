package controller

import (
	"context"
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
	if p := h.pods("run1")["spark-a"]; p == nil || p.Labels[labelAttempt] != "2" {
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
			Labels: map[string]string{labelRun: "run1", labelNode: "spark-b", labelAttempt: "1"},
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
