package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func (h *nfpHarness) reconcileResult(node string) ctrl.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
	if err != nil {
		h.t.Fatalf("Reconcile(%s): %v", node, err)
	}
	return res
}

func joiningWorkerNode(name string, createdAt time.Time, labels map[string]string) *corev1.Node {
	n := nfpNode(name, labels)
	n.CreationTimestamp = metav1.NewTime(createdAt)
	return n
}

func countHardwareDriftEvents(evts []string) int {
	n := 0
	for _, e := range evts {
		if strings.Contains(e, burninv1alpha1.EventReasonHardwareDrift) {
			n++
		}
	}
	return n
}

// TestNodeFingerprint_JoinRampWithinBoundShowsStartingAndEmitsNoDrift proves
// that a worker ramping 0 -> 1 -> 4 GPUs within the startup grace bound is
// reported as starting while below inventory and emits zero HardwareDrift
// warnings.
func TestNodeFingerprint_JoinRampWithinBoundShowsStartingAndEmitsNoDrift(t *testing.T) {
	joinAt := time.Unix(1750000000, 0).UTC()
	baseLabels := func() map[string]string {
		return map[string]string{
			"kubernetes.io/arch":                      "arm64",
			"glimmer.ai/gpu-arch":                     "sm_120",
			"glimmer.ai/gpu-vendor":                   "nvidia",
			burninv1alpha1.LabelExpectedGPUCountKey(): "4",
		}
	}

	h := newNFPHarness(t, joiningWorkerNode("worker-join", joinAt, baseLabels()))
	h.nowVal = joinAt

	// Step 1: 0 GPUs at join -> starting, no HardwareDrift, requeued.
	res := h.reconcileResult("worker-join")
	fp := h.fingerprint("worker-join")
	if len(fp.Status.GPUs) != 0 {
		t.Fatalf("step 0: gpus = %d, want 0", len(fp.Status.GPUs))
	}
	cond := drifted(fp)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != burninv1alpha1.ReasonFingerprintStarting || !strings.Contains(strings.ToLower(cond.Message), "starting") {
		t.Fatalf("step 0: condition = %+v, want Drifted=False/Starting with 'starting' message", cond)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("step 0: RequeueAfter = %v, want > 0 to enforce startup bound", res.RequeueAfter)
	}
	if n := countHardwareDriftEvents(h.events()); n != 0 {
		t.Fatalf("step 0: got %d HardwareDrift events, want 0", n)
	}

	// Step 2: GPU software starts; gpu.product arrives before gpu.count, so
	// gpusFromLabels reports 1 GPU -> still starting, zero HardwareDrift.
	h.nowVal = joinAt.Add(2 * time.Minute)
	step1 := baseLabels()
	step1["nvidia.com/gpu.product"] = "NVIDIA-B200"
	h.relabel("worker-join", step1)
	res = h.reconcileResult("worker-join")
	fp = h.fingerprint("worker-join")
	if len(fp.Status.GPUs) != 1 {
		t.Fatalf("step 1: gpus = %d, want 1", len(fp.Status.GPUs))
	}
	cond = drifted(fp)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != burninv1alpha1.ReasonFingerprintStarting || !strings.Contains(strings.ToLower(cond.Message), "starting") {
		t.Fatalf("step 1: condition = %+v, want Drifted=False/Starting", cond)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("step 1: RequeueAfter = %v, want > 0", res.RequeueAfter)
	}
	if n := countHardwareDriftEvents(h.events()); n != 0 {
		t.Fatalf("step 1: got %d HardwareDrift events, want 0", n)
	}

	// Step 3: all 4 GPUs are advertised within the bound -> baseline captured,
	// no longer starting, zero HardwareDrift warnings.
	h.nowVal = joinAt.Add(4 * time.Minute)
	step4 := baseLabels()
	step4["nvidia.com/gpu.product"] = "NVIDIA-B200"
	step4["nvidia.com/gpu.count"] = "4"
	h.relabel("worker-join", step4)
	h.reconcile("worker-join")
	fp = h.fingerprint("worker-join")
	if len(fp.Status.GPUs) != 4 {
		t.Fatalf("step 4: gpus = %d, want 4", len(fp.Status.GPUs))
	}
	cond = drifted(fp)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != burninv1alpha1.ReasonFingerprintBaselineCaptured {
		t.Fatalf("step 4: condition = %+v, want Drifted=False/BaselineCaptured", cond)
	}
	if n := countHardwareDriftEvents(h.events()); n != 0 {
		t.Fatalf("step 4: got %d HardwareDrift events, want 0", n)
	}
}

// TestNodeFingerprint_JoinStaysShortPastBoundRaisesOneHardwareDrift proves that
// a joining worker stuck at 3 of 4 GPUs past the startup bound raises exactly
// one HardwareDrift warning and does not repeat it on subsequent reconciles.
func TestNodeFingerprint_JoinStaysShortPastBoundRaisesOneHardwareDrift(t *testing.T) {
	joinAt := time.Unix(1750000000, 0).UTC()
	labels := map[string]string{
		"kubernetes.io/arch":                   "arm64",
		"glimmer.ai/gpu-arch":                  "sm_120",
		"glimmer.ai/gpu-vendor":                "nvidia",
		"burnin.glimmer.ai/expected-gpu-count": "4",
	}

	h := newNFPHarness(t, joiningWorkerNode("worker-short", joinAt, labels))
	h.nowVal = joinAt
	h.reconcile("worker-short")

	// Comes up to 3 of 4 within the bound -> still starting, no warning yet.
	h.nowVal = joinAt.Add(3 * time.Minute)
	three := map[string]string{
		"kubernetes.io/arch":                   "arm64",
		"glimmer.ai/gpu-arch":                  "sm_120",
		"glimmer.ai/gpu-vendor":                "nvidia",
		"burnin.glimmer.ai/expected-gpu-count": "4",
		"nvidia.com/gpu.product":               "NVIDIA-B200",
		"nvidia.com/gpu.count":                 "3",
	}
	h.relabel("worker-short", three)
	h.reconcile("worker-short")
	if n := countHardwareDriftEvents(h.events()); n != 0 {
		t.Fatalf("within bound at 3/4: got %d HardwareDrift events, want 0", n)
	}

	// Past the bound (11m) while still at 3 of 4 -> ONE HardwareDrift warning.
	h.nowVal = joinAt.Add(11 * time.Minute)
	h.reconcile("worker-short")
	fp := h.fingerprint("worker-short")
	cond := drifted(fp)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != burninv1alpha1.ReasonFingerprintIncompleteInventory {
		t.Fatalf("past bound at 3/4: condition = %+v, want Drifted=True/IncompleteInventory", cond)
	}
	evts := h.events()
	if n := countHardwareDriftEvents(evts); n != 1 {
		t.Fatalf("past bound at 3/4: got %d HardwareDrift events (%v), want 1", n, evts)
	}

	// Further reconciles at the same 3/4 reading must NOT emit more events.
	for _, delta := range []time.Duration{12 * time.Minute, 15 * time.Minute, 20 * time.Minute} {
		h.nowVal = joinAt.Add(delta)
		h.reconcile("worker-short")
	}
	if evts := h.events(); countHardwareDriftEvents(evts) != 0 {
		t.Fatalf("repeated readings at 3/4: got extra HardwareDrift events %v, want 0", evts)
	}
}

// TestNodeFingerprint_InServiceDropRaisesOneHardwareDriftImmediately proves
// that a worker already in service (all 4 GPUs offered) that drops 4 -> 3
// raises ONE HardwareDrift warning immediately with no startup grace delay and
// does not repeat it on subsequent reconciles.
func TestNodeFingerprint_InServiceDropRaisesOneHardwareDriftImmediately(t *testing.T) {
	joinAt := time.Unix(1750000000, 0).UTC()
	four := map[string]string{
		"kubernetes.io/arch":                   "arm64",
		"glimmer.ai/gpu-arch":                  "sm_120",
		"glimmer.ai/gpu-vendor":                "nvidia",
		"burnin.glimmer.ai/expected-gpu-count": "4",
		"nvidia.com/gpu.product":               "NVIDIA-B200",
		"nvidia.com/gpu.count":                 "4",
	}

	h := newNFPHarness(t, joiningWorkerNode("worker-live", joinAt, four))
	h.nowVal = joinAt
	h.reconcile("worker-live")
	if n := countHardwareDriftEvents(h.events()); n != 0 {
		t.Fatalf("baseline 4/4: got %d HardwareDrift events, want 0", n)
	}

	// Drop 4 -> 3 just 1 minute after join (well within the startup bound):
	// because the worker was already in service, HardwareDrift fires at once.
	h.nowVal = joinAt.Add(1 * time.Minute)
	three := map[string]string{
		"kubernetes.io/arch":                   "arm64",
		"glimmer.ai/gpu-arch":                  "sm_120",
		"glimmer.ai/gpu-vendor":                "nvidia",
		"burnin.glimmer.ai/expected-gpu-count": "4",
		"nvidia.com/gpu.product":               "NVIDIA-B200",
		"nvidia.com/gpu.count":                 "3",
	}
	h.relabel("worker-live", three)
	h.reconcile("worker-live")

	fp := h.fingerprint("worker-live")
	cond := drifted(fp)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != burninv1alpha1.ReasonFingerprintDigestChanged {
		t.Fatalf("in-service drop 4->3: condition = %+v, want Drifted=True/DigestChanged", cond)
	}
	evts := h.events()
	if n := countHardwareDriftEvents(evts); n != 1 {
		t.Fatalf("in-service drop 4->3: got %d HardwareDrift events (%v), want 1", n, evts)
	}

	// Repeated reconciles while still at 3 GPUs emit no further warnings.
	for _, delta := range []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute} {
		h.nowVal = joinAt.Add(delta)
		h.reconcile("worker-live")
	}
	if evts := h.events(); countHardwareDriftEvents(evts) != 0 {
		t.Fatalf("repeated readings after 4->3: got extra HardwareDrift events %v, want 0", evts)
	}
}
