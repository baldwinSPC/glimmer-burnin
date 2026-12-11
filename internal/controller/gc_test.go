package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Garbage collection during a run (ReapRendezvous, issue #645).

var bandwidthFloor = burninv1alpha1.Threshold{
	Metric: "bandwidthGbps", Comparison: burninv1alpha1.GTE, Value: "89",
}

func TestReapRendezvous_APassingPairLeavesNoServiceAndNoPods(t *testing.T) {
	h := newPairHarness(t, bandwidthFloor)
	h.r.ReapRendezvous = true
	server, client := runPairToStart(h)
	if n := len(h.rendezvousServices("run1")); n != 1 {
		t.Fatalf("setup: %d rendezvous Services, want 1", n)
	}
	h.finishPod(client, 0, ibClientStdout, "Completed")
	h.finishPod(server, 0, ibServerStdout, "Completed")
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	if run.Status.Results[0].Phase != burninv1alpha1.RunPassed {
		t.Fatalf("setup: pair phase = %q, want Passed: %s", run.Status.Results[0].Phase, run.Status.Results[0].Message)
	}
	if got := h.rendezvousServices("run1"); len(got) != 0 {
		t.Errorf("%d rendezvous Service(s) left after the pair passed", len(got))
	}
	if got := h.allPods("run1"); len(got) != 0 {
		t.Errorf("%d pod(s) left after the pair passed with its logs read", len(got))
	}
	// The evidence the pods carried is in status, which is why they could go.
	if got := run.Status.Results[0].Metrics["bandwidthGbps"]; got != "99.63" {
		t.Errorf("bandwidthGbps = %q, want 99.63", got)
	}
}

// A failing attempt is what somebody will be asked about, so its pods stay for
// `kubectl logs` until the run's TTL. Its Service is no use to anyone.
func TestReapRendezvous_AFailingPairKeepsItsPodsForThePostMortem(t *testing.T) {
	h := newPairHarness(t, burninv1alpha1.Threshold{
		Metric: "bandwidthGbps", Comparison: burninv1alpha1.GTE, Value: "200",
	})
	h.r.ReapRendezvous = true
	server, client := runPairToStart(h)
	h.finishPod(client, 0, ibClientStdout, "Completed")
	h.finishPod(server, 0, ibServerStdout, "Completed")
	h.reconcileUntilSettled("run1")

	if got := h.run("run1").Status.Results[0].Phase; got != burninv1alpha1.RunFailed {
		t.Fatalf("setup: pair phase = %q, want Failed", got)
	}
	if got := h.rendezvousServices("run1"); len(got) != 0 {
		t.Errorf("%d rendezvous Service(s) left after the pair finished", len(got))
	}
	if got := h.allPods("run1"); len(got) != 2 {
		t.Errorf("%d pod(s) left after the pair FAILED, want both ends kept for the post-mortem", len(got))
	}
}

// A passing attempt whose logs could not all be read keeps its pods: they are
// the only copy of what was not harvested.
func TestReapRendezvous_APassWithAnUnreadLogKeepsItsPods(t *testing.T) {
	h := newPairHarness(t, bandwidthFloor)
	h.r.ReapRendezvous = true
	server, client := runPairToStart(h)
	h.finishPod(client, 0, ibClientStdout, "Completed")
	h.finishPod(server, 0, ibServerStdout, "Completed")
	logs := h.r.PodLogs
	h.r.PodLogs = func(ctx context.Context, ns, name string) (string, error) {
		if name == server.Name {
			return "", fmt.Errorf("injected: log stream refused")
		}
		return logs(ctx, ns, name)
	}
	h.reconcileUntilSettled("run1")

	if got := h.run("run1").Status.Results[0].Phase; got != burninv1alpha1.RunPassed {
		t.Fatalf("setup: pair phase = %q, want Passed (the client's log carries every thresholded metric)", got)
	}
	if got := h.allPods("run1"); len(got) != 2 {
		t.Errorf("%d pod(s) left, want both: the server's log was never read", len(got))
	}
}

// Off, which is the default, nothing changes: every Service and pod stays until
// the run is collected.
func TestReapRendezvous_OffKeepsEverything(t *testing.T) {
	h := newPairHarness(t, bandwidthFloor)
	server, client := runPairToStart(h)
	h.finishPod(client, 0, ibClientStdout, "Completed")
	h.finishPod(server, 0, ibServerStdout, "Completed")
	h.reconcileUntilSettled("run1")

	if got := h.rendezvousServices("run1"); len(got) != 1 {
		t.Errorf("%d rendezvous Service(s), want the 1 a run without reaping keeps", len(got))
	}
	if got := h.allPods("run1"); len(got) != 2 {
		t.Errorf("%d pod(s), want both", len(got))
	}
}

func TestReapRendezvous_APassingGroupLeavesNoServiceAndNoPods(t *testing.T) {
	nodes := []string{"spark-a", "spark-b", "spark-c"}
	h := newHarness(t,
		gb10Node(nodes[0]), gb10Node(nodes[1]), gb10Node(nodes[2]),
		groupTest("nccl-group"),
		profile("acceptance", nil, false, testRef("nccl-group")),
		groupRun("run1", "acceptance", nodes...),
	)
	h.r.ReapRendezvous = true
	h.startGroup("run1", len(nodes))
	h.finishPod(h.rankPod("run1", 0), 0, ncclRootStdout, "Completed")
	for rank := 1; rank < len(nodes); rank++ {
		h.finishPod(h.rankPod("run1", rank), 0, ncclWorkerStdout, "Completed")
	}
	h.reconcileUntilSettled("run1")

	if got := h.run("run1").Status.Results[0].Phase; got != burninv1alpha1.RunPassed {
		t.Fatalf("setup: group phase = %q, want Passed", got)
	}
	if got := h.rendezvousServices("run1"); len(got) != 0 {
		t.Errorf("%d rendezvous Service(s) left after the group passed", len(got))
	}
	if got := h.allPods("run1"); len(got) != 0 {
		t.Errorf("%d pod(s) left after the group passed", len(got))
	}
}

// Nothing is deleted before the status recording its attempt is durable — the
// rule every other pod deletion here obeys. Checked AT the delete, against the
// stored run, because afterwards every ordering looks the same.
func TestReapRendezvous_DeletesOnlyWhatDurableStatusJustifies(t *testing.T) {
	var violations []string
	var reaped int
	watch := func(inner client.Client) interceptor.Funcs {
		return interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				switch obj.(type) {
				case *corev1.Pod, *corev1.Service:
					reaped++
					var run burninv1alpha1.BurnInRun
					if err := inner.Get(ctx, types.NamespacedName{Namespace: "burnin", Name: "run1"}, &run); err != nil {
						violations = append(violations, fmt.Sprintf("%s deleted with the run unreadable: %v", obj.GetName(), err))
					} else if len(run.Status.Results) == 0 || !attemptClosed(&run.Status.Results[0], 1) {
						violations = append(violations, fmt.Sprintf("%s deleted before attempt 1 was durably closed", obj.GetName()))
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		}
	}
	h := newHarnessWithInterceptor(t, watch,
		gb10Node("spark-a"), gb10Node("spark-b"),
		pairTest("ib", bandwidthFloor),
		profile("fabric", nil, false, testRef("ib")),
		pairRun("run1", "fabric", "spark-a", "spark-b"),
	)
	h.r.ReapRendezvous = true
	server, client := runPairToStart(h)
	h.finishPod(client, 0, ibClientStdout, "Completed")
	h.finishPod(server, 0, ibServerStdout, "Completed")
	h.nowVal = h.nowVal.Add(time.Second)
	h.reconcileUntilSettled("run1")

	if reaped == 0 {
		t.Fatal("nothing was deleted, so nothing was tested")
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func attemptClosed(res *burninv1alpha1.TestResult, attempt int32) bool {
	for _, a := range res.Attempts {
		if a.Attempt == attempt {
			return a.Phase.IsTerminal()
		}
	}
	return false
}
