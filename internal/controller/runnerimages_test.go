package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func digestRef(repo, hexChar string) string {
	return repo + "@sha256:" + strings.Repeat(hexChar, 64)
}

// finishPodRan is finishPod plus what the kubelet reports about the image the
// runner container ran.
func (h *harness) finishPodRan(pod *corev1.Pod, exitCode int, stdout, reason, imageID string) {
	h.t.Helper()
	h.finishPod(pod, exitCode, stdout, reason)
	pod.Status.ContainerStatuses[0].ImageID = imageID
	pod.Status.ContainerStatuses[0].Image = "ghcr.io/example/runner:v1"
	if err := h.c.Status().Update(context.Background(), pod); err != nil {
		h.t.Fatalf("update pod status: %v", err)
	}
}

// The digest that ran, from pod status, reaches the result and every envelope
// that carries it — including the test's own completion delivery, which is
// sent from inside completeAttempt.
func TestRunnerImages_NodeScopeRecordsTheDigestThatRan(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4", burninv1alpha1.Threshold{Metric: "nonfiniteCount", Comparison: burninv1alpha1.EQ, Value: "0"}),
		cmSink("results", "burnin-results"),
		profile("acceptance", []string{"results"}, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcile("run1")
	h.reconcile("run1")
	ran := digestRef("ghcr.io/example/runner", "a")
	h.finishPodRan(h.pods("run1")["spark-a"], 0, fp4Stdout, "Completed", "docker-pullable://"+ran)
	h.reconcileUntilSettled("run1")

	res := h.run("run1").Status.Results[0]
	if res.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q: %s", res.Phase, res.Message)
	}
	if want := []string{ran}; !reflect.DeepEqual(res.RunnerImages, want) {
		t.Errorf("RunnerImages = %v, want %v (scheme prefix dropped)", res.RunnerImages, want)
	}
	for _, reason := range []contract.Reason{contract.ReasonTestCompleted, contract.ReasonPhaseChanged} {
		envs := h.envelopesWithReason("burnin-results", reason)
		if len(envs) == 0 {
			t.Fatalf("no %s delivery", reason)
		}
		for _, e := range envs {
			if reason == contract.ReasonPhaseChanged && e.Phase != string(burninv1alpha1.RunPassed) {
				continue // Running: no result yet
			}
			if len(e.Results) == 0 || !reflect.DeepEqual(e.Results[0].RunnerImages, []string{ran}) {
				t.Errorf("%s/%s delivery results = %+v, want runnerImages %v", reason, e.Phase, e.Results, ran)
			}
		}
	}
}

// Both ends of a link ran code; a verdict about the link names both.
func TestRunnerImages_PairRecordsBothEnds(t *testing.T) {
	h := newPairHarness(t)
	server, client := runPairToStart(h)
	serverRan, clientRan := digestRef("ghcr.io/example/ib", "b"), digestRef("ghcr.io/example/ib", "c")
	h.finishPodRan(client, 0, ibClientStdout, "Completed", clientRan)
	h.finishPodRan(server, 0, ibServerStdout, "Completed", serverRan)
	h.reconcileUntilSettled("run1")

	res := h.run("run1").Status.Results[0]
	if want := []string{serverRan, clientRan}; !reflect.DeepEqual(res.RunnerImages, want) {
		t.Errorf("RunnerImages = %v, want both ends %v", res.RunnerImages, want)
	}
}

func TestRunnerImages_GroupRecordsEveryRank(t *testing.T) {
	nodes := []string{"spark-a", "spark-b", "spark-c"}
	h := newHarness(t,
		gb10Node(nodes[0]), gb10Node(nodes[1]), gb10Node(nodes[2]),
		groupTest("nccl-group"),
		profile("acceptance", nil, false, testRef("nccl-group")),
		groupRun("run1", "acceptance", nodes...),
	)
	h.startGroup("run1", len(nodes))
	root, odd := digestRef("ghcr.io/example/nccl", "d"), digestRef("ghcr.io/example/nccl", "e")
	h.finishPodRan(h.rankPod("run1", 0), 0, ncclRootStdout, "Completed", root)
	h.finishPodRan(h.rankPod("run1", 1), 0, ncclWorkerStdout, "Completed", root)
	h.finishPodRan(h.rankPod("run1", 2), 0, ncclWorkerStdout, "Completed", odd)
	h.reconcileUntilSettled("run1")

	res := h.run("run1").Status.Results[0]
	if want := []string{root, odd}; !reflect.DeepEqual(res.RunnerImages, want) {
		t.Errorf("RunnerImages = %v, want every rank's image once %v", res.RunnerImages, want)
	}
}

func TestNoteRunnerImages(t *testing.T) {
	pod := func(name, imageID string) *corev1.Pod {
		return &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: name, ImageID: imageID}}}}
	}
	var res burninv1alpha1.TestResult
	if noteRunnerImages(&res, nil, pod("runner", ""), pod("sidecar", "x@sha256:1")) {
		t.Error("a nil pod, a runner that never started, or another container changed the result")
	}
	if len(res.RunnerImages) != 0 {
		t.Fatalf("RunnerImages = %v, want none", res.RunnerImages)
	}
	if !noteRunnerImages(&res, pod("runner", "docker://z@sha256:2"), pod("runner", "a@sha256:1")) {
		t.Error("new images did not report a change")
	}
	if noteRunnerImages(&res, pod("runner", "a@sha256:1")) {
		t.Error("an image already noted reported a change")
	}
	if want := []string{"a@sha256:1", "z@sha256:2"}; !reflect.DeepEqual(res.RunnerImages, want) {
		t.Errorf("RunnerImages = %v, want sorted %v", res.RunnerImages, want)
	}
}
