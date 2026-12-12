package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// pinnedNode reads back the node a pod is pinned to: the single value of the
// required metadata.name field match. Empty when the pod is not pinned that
// way, which is itself a failure for any test that calls it.
func pinnedNode(pod *corev1.Pod) string {
	na := pod.Spec.Affinity
	if na == nil || na.NodeAffinity == nil || na.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	terms := na.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchFields) != 1 || len(terms[0].MatchExpressions) != 0 {
		return ""
	}
	f := terms[0].MatchFields[0]
	if f.Key != "metadata.name" || f.Operator != corev1.NodeSelectorOpIn || len(f.Values) != 1 {
		return ""
	}
	return f.Values[0]
}

// A pod is pinned by the node's NAME, never by the kubernetes.io/hostname
// label, which the kubelet sets from its own flags and which differs from the
// node name on some distributions. A nodeSelector on it would leave the pod
// Pending, or land it on a different node that carries the label.
func TestPodIsPinnedByNodeNameNotHostnameLabel(t *testing.T) {
	run := newRun("run1", "acceptance", "spark-a")
	// The node's name is spark-a but its hostname label says something else.
	node := gb10Node("spark-a")
	node.Labels[corev1.LabelHostname] = "ip-10-0-0-7.internal"
	h := newHarness(t, node, smokeTest("t"), profile("acceptance", nil, false, testRef("t")), run)

	h.reconcile("run1")
	h.reconcile("run1")
	pod := h.pods("run1")["spark-a"]
	if pod == nil {
		t.Fatal("no pod was created for spark-a")
	}
	if got := pinnedNode(pod); got != "spark-a" {
		t.Fatalf("pod pinned to %q, want the node NAME spark-a; affinity=%+v", got, pod.Spec.Affinity)
	}
	if _, ok := pod.Spec.NodeSelector[corev1.LabelHostname]; ok {
		t.Errorf("pod still selects on the hostname label: %v", pod.Spec.NodeSelector)
	}
}
