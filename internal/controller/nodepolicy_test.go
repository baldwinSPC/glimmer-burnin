package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestIsDeviceResource(t *testing.T) {
	for name, want := range map[corev1.ResourceName]bool{
		"cpu":                            false,
		"memory":                         false,
		"hugepages-2Mi":                  false,
		"ephemeral-storage":              false,
		"kubernetes.io/whatever":         false,
		"attachable.kubernetes.io/thing": false,
		"example.com/accelerator":        true,
		"rdma/rdma_shared_device_a":      true,
	} {
		if got := isDeviceResource(name); got != want {
			t.Errorf("isDeviceResource(%q) = %t, want %t", name, got, want)
		}
	}
}

func TestIsOccupant(t *testing.T) {
	dev := corev1.ResourceList{"example.com/accelerator": resource.MustParse("1")}
	withDevice := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Labels: map[string]string{"app": "tenant"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Limits: dev}}}},
		}
	}
	plain := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "q", Labels: map[string]string{"app": "web"}}}

	if !isOccupant(withDevice(), nil, nil) {
		t.Error("a pod holding a device is not an occupant under the default selection")
	}
	if isOccupant(plain, nil, nil) {
		t.Error("a pod holding no device is an occupant under the default selection")
	}

	ds := withDevice()
	ds.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet", Name: "x"}}
	if isOccupant(ds, nil, nil) {
		t.Error("a DaemonSet pod is an occupant although ignoreDaemonSets defaults to true")
	}
	if !isOccupant(ds, &burninv1alpha1.DrainSpec{IgnoreDaemonSets: new(bool)}, nil) {
		t.Error("ignoreDaemonSets=false does not count a DaemonSet pod")
	}

	mirror := withDevice()
	mirror.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	if isOccupant(mirror, nil, nil) {
		t.Error("a static pod is an occupant; the Eviction API cannot remove it")
	}
	ours := withDevice()
	ours.Labels[labelRun] = "some-run"
	if isOccupant(ours, nil, nil) {
		t.Error("a burn-in runner pod is an occupant")
	}
	done := withDevice()
	done.Status.Phase = corev1.PodSucceeded
	if isOccupant(done, nil, nil) {
		t.Error("a terminated pod is an occupant")
	}

	all, _ := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{})
	if !isOccupant(plain, nil, all) {
		t.Error("an empty podSelector does not select every pod")
	}
	web, _ := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}})
	if isOccupant(withDevice(), nil, web) || !isOccupant(plain, nil, web) {
		t.Error("a non-empty podSelector does not select exactly the pods it matches")
	}
}

func TestUnallocatableDevices(t *testing.T) {
	node := &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
		"example.com/accelerator": resource.MustParse("4"),
		"cpu":                     resource.MustParse("1"),
	}}}
	test := func(name string, limits corev1.ResourceList) plannedTest {
		var pt plannedTest
		pt.Name = name
		pt.Spec.Resources.Limits = limits
		return pt
	}
	got := unallocatableDevices([]plannedTest{
		test("fits", corev1.ResourceList{"example.com/accelerator": resource.MustParse("4"), "cpu": resource.MustParse("64")}),
		test("too-many", corev1.ResourceList{"example.com/accelerator": resource.MustParse("8")}),
		test("absent", corev1.ResourceList{"other.example/nic": resource.MustParse("1")}),
	}, node)
	if len(got) != 2 || !strings.Contains(got[0], "absent") || !strings.Contains(got[1], "too-many") {
		t.Errorf("unallocatableDevices = %q, want the absent and the oversized device only (cpu is not a device)", got)
	}
}

func TestFailurePolicyDefaults(t *testing.T) {
	var unset *burninv1alpha1.FailurePolicy
	if unset.EffectiveAction() != burninv1alpha1.FailureKeepCordoned {
		t.Error("an absent spec.onFailure must hold a failed node: KeepCordoned")
	}
	if (&burninv1alpha1.FailurePolicy{}).EffectiveAction() != burninv1alpha1.FailureKeepCordoned {
		t.Error("spec.onFailure: {} must hold, KeepCordoned")
	}
	var d *burninv1alpha1.DrainSpec
	if d.EffectiveMode() != burninv1alpha1.DrainRefuse {
		t.Error("an absent spec.target.drain must be Refuse")
	}
	var p *burninv1alpha1.PreflightSpec
	if p.Enabled(burninv1alpha1.PreflightNodeExists) {
		t.Error("an absent spec.preflight must run no checks")
	}
	p = &burninv1alpha1.PreflightSpec{Skip: []burninv1alpha1.PreflightCheck{burninv1alpha1.PreflightNodeReady}}
	if !p.Enabled(burninv1alpha1.PreflightNodeExists) || p.Enabled(burninv1alpha1.PreflightNodeReady) {
		t.Error("skip does not skip exactly what it names")
	}
}

// TestAFailureHoldIsUndoneExactly: a release puts back what the run found and
// removes only what the hold added — a taint or label somebody else placed
// first survives it.
func TestAFailureHoldIsUndoneExactly(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "r", UID: "u"}}
	run.Spec.OnFailure = &burninv1alpha1.FailurePolicy{Action: burninv1alpha1.FailureTaint, Label: "verdict"}

	theirs := corev1.Taint{Key: "someone/else", Effect: corev1.TaintEffectNoSchedule}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{}}}
	node.Spec.Taints = []corev1.Taint{theirs}
	applyFailureHold(node, run, false)

	if node.Spec.Unschedulable {
		t.Error("Taint cordoned the node")
	}
	if len(node.Spec.Taints) != 2 || node.Labels["verdict"] != "Failed" {
		t.Fatalf("hold did not taint and label: taints=%v labels=%v", node.Spec.Taints, node.Labels)
	}
	rec, ok := parseFailureHold(node.Annotations[burninv1alpha1.AnnotationFailureHold])
	if !ok || rec.Run != "ns/r/u" || rec.TaintKey != burninv1alpha1.DefaultFailureTaintKey {
		t.Fatalf("hold record = %+v", rec)
	}

	if releaseFailureHold(context.Background(), node) {
		t.Fatal("a hold was released without a release request")
	}
	node.Annotations[burninv1alpha1.AnnotationReleaseHold] = "x"
	if !releaseFailureHold(context.Background(), node) {
		t.Fatal("a requested release did nothing")
	}
	if len(node.Spec.Taints) != 1 || node.Spec.Taints[0] != theirs {
		t.Errorf("taints after release = %v, want only the one somebody else placed", node.Spec.Taints)
	}
	if _, ok := node.Labels["verdict"]; ok {
		t.Error("label survived the release")
	}
	if len(node.Annotations) != 0 {
		t.Errorf("annotations after release = %v", node.Annotations)
	}

	// KeepCordoned restores the recorded prior, and leaves a cordon alone when
	// a live burn-in stamps the node.
	run.Spec.OnFailure = &burninv1alpha1.FailurePolicy{}
	node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}
	applyFailureHold(node, run, false)
	if !node.Spec.Unschedulable {
		t.Fatal("KeepCordoned did not cordon")
	}
	node.Annotations[burninv1alpha1.AnnotationCordonOwner] = "ns/other/u2"
	node.Annotations[burninv1alpha1.AnnotationReleaseHold] = "x"
	releaseFailureHold(context.Background(), node)
	if !node.Spec.Unschedulable {
		t.Error("the release uncordoned a node another run is holding")
	}
}

// TestNoPreflightMeansNoRefusal: a run without spec.preflight (and with the
// drain opted out of) is not refused for a target that does not exist.
func TestNoPreflightMeansNoRefusal(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{}
	run.Spec.Target.Drain = &burninv1alpha1.DrainSpec{Mode: burninv1alpha1.DrainNone}
	h := newHarness(t)
	failures, ran, err := h.r.preflight(context.Background(), run, &plan{Targets: []string{"no-such-node"}})
	if err != nil || failures != nil || ran != nil {
		t.Errorf("preflight with no spec = %v, %v, %v; want nothing run", failures, ran, err)
	}
	run.Spec.Preflight = &burninv1alpha1.PreflightSpec{}
	failures, _, err = h.r.preflight(context.Background(), run, &plan{Targets: []string{"no-such-node"}})
	if err != nil || len(failures) != 1 || !strings.Contains(failures[0], "NodeExists") {
		t.Errorf("preflight = %v, %v; want one NodeExists failure", failures, err)
	}
}

// podNodeNameIndex lets the fake client serve the spec.nodeName field selector
// the drain lists by, which a real apiserver serves natively.
func podNodeNameIndex(obj client.Object) []string {
	return []string{obj.(*corev1.Pod).Spec.NodeName}
}
