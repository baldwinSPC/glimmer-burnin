package controller

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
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
	ours.Labels[labelRun()] = "some-run"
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
	}, node, nil)
	if len(got) != 2 || !strings.Contains(got[0], "absent") || !strings.Contains(got[1], "too-many") {
		t.Errorf("unallocatableDevices = %q, want the absent and the oversized device only (cpu is not a device)", got)
	}
}

// TestFabricResourcesAreCheckedByExactlyOneCheck: the NIC/RDMA resources of a
// Pair or Group test belong to FabricPrerequisites, and everything else —
// every accelerator, and every resource of a Node-scope test — to
// DevicesAllocatable. No missing resource is reported twice or not at all.
func TestFabricResourcesAreCheckedByExactlyOneCheck(t *testing.T) {
	node := &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
		"nvidia.com/gpu": resource.MustParse("1"),
	}}}
	test := func(name string, scope burninv1alpha1.TestScope) plannedTest {
		var pt plannedTest
		pt.Name = name
		pt.Spec.Scope = scope
		pt.Spec.Resources.Limits = corev1.ResourceList{
			"nvidia.com/gpu":            resource.MustParse("2"),
			"rdma/rdma_shared_device_a": resource.MustParse("1"),
		}
		return pt
	}
	tests := []plannedTest{
		test("node", burninv1alpha1.ScopeNode),
		test("pair", burninv1alpha1.ScopePair),
		test("group", burninv1alpha1.ScopeGroup),
	}
	devices := unallocatableDevices(tests, node, isFabricResourceOf)
	fabric := unallocatableDevices(tests, node, func(t *plannedTest, r corev1.ResourceName) bool { return !isFabricResourceOf(t, r) })

	for _, want := range []string{"test group requests 2 nvidia.com/gpu", "test node requests 1 rdma/", "test node requests 2 nvidia.com/gpu", "test pair requests 2 nvidia.com/gpu"} {
		if !containsLine(devices, want) {
			t.Errorf("DevicesAllocatable = %q, missing %q", devices, want)
		}
	}
	if len(devices) != 4 {
		t.Errorf("DevicesAllocatable = %q, want exactly the three accelerators and the Node test's RDMA resource", devices)
	}
	if len(fabric) != 2 || !containsLine(fabric, "test group requests 1 rdma/") || !containsLine(fabric, "test pair requests 1 rdma/") {
		t.Errorf("FabricPrerequisites = %q, want the RDMA resource of the Pair and the Group test only", fabric)
	}
}

func containsLine(lines []string, sub string) bool {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

// TestUnresolvableImages: a test whose runner image cannot resolve for the
// node's vendor is named; an explicit image, or an unknown vendor with a
// default, is not.
func TestUnresolvableImages(t *testing.T) {
	var pinned, byVendor plannedTest
	pinned.Name = "pinned"
	pinned.Spec.Kind = burninv1alpha1.KindCustom
	pinned.Spec.Runner = &burninv1alpha1.RunnerSpec{Image: "registry.invalid/x:v1"}
	byVendor.Name = "by-vendor"
	byVendor.Spec.Kind = burninv1alpha1.KindCustom
	byVendor.Spec.Runner = &burninv1alpha1.RunnerSpec{ImagesByVendor: []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: "registry.invalid/n:v1"}}}
	tests := []plannedTest{pinned, byVendor}

	if got := unresolvableImages(tests, []string{"nvidia"}); len(got) != 0 {
		t.Errorf("nvidia node: %q, want every image to resolve", got)
	}
	got := unresolvableImages(tests, []string{"amd"})
	if len(got) != 1 || !strings.HasPrefix(got[0], "test by-vendor: ") {
		t.Errorf("amd node: %q, want only by-vendor named", got)
	}
}

// TestPreflightConditionsAreOnePerCheck: every check that ran becomes its own
// condition, True or False, and a check that did not run has none.
func TestPreflightConditionsAreOnePerCheck(t *testing.T) {
	r := &BurnInRunReconciler{}
	run := &burninv1alpha1.BurnInRun{}
	o := &preflightOutcome{
		ran:      []string{"NodeReady", "DeviceCount", "NodeOccupied"},
		failures: map[string][]string{"NodeReady": {"a: NodeReady: not ready"}},
		notes:    map[string][]string{"DeviceCount": {"b (no NodeFingerprint)"}},
	}
	r.applyPreflightConditions(run, o, 2)

	want := map[string]metav1.ConditionStatus{
		"PreflightNodeReady":    metav1.ConditionFalse,
		"PreflightDeviceCount":  metav1.ConditionTrue,
		"PreflightNodeOccupied": metav1.ConditionTrue,
	}
	if len(run.Status.Conditions) != len(want) {
		t.Fatalf("conditions = %+v, want exactly %d", run.Status.Conditions, len(want))
	}
	for _, c := range run.Status.Conditions {
		if want[c.Type] != c.Status {
			t.Errorf("%s = %s, want %s", c.Type, c.Status, want[c.Type])
		}
	}
	if c := run.Status.Conditions[1]; !strings.Contains(c.Message, "not compared on b") {
		t.Errorf("DeviceCount passed without saying what it could not compare: %q", c.Message)
	}
	if m := preflightAdmittedMessage(o); !strings.Contains(m, "NodeReady failed") || !strings.Contains(m, "PreflightNodeReady") {
		t.Errorf("Admitted message %q does not point at the failing check's condition", m)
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
	rec, ok := parseFailureHold(node.Annotations[burninv1alpha1.AnnotationFailureHoldKey()])
	if !ok || rec.Run != "ns/r/u" || rec.TaintKey != burninv1alpha1.FailureTaintKey() {
		t.Fatalf("hold record = %+v", rec)
	}

	if releaseFailureHold(context.Background(), node) {
		t.Fatal("a hold was released without a release request")
	}
	node.Annotations[burninv1alpha1.AnnotationReleaseHoldKey()] = "x"
	if !releaseFailureHold(context.Background(), node) {
		t.Fatal("a requested release did nothing")
	}
	if len(node.Spec.Taints) != 1 || node.Spec.Taints[0] != theirs {
		t.Errorf("taints after release = %v, want only the one somebody else placed", node.Spec.Taints)
	}
	if _, ok := node.Labels["verdict"]; ok {
		t.Error("label survived the release")
	}
	// Only the record of the release is left: the run it names never holds
	// the node again (#1145).
	if want := map[string]string{burninv1alpha1.AnnotationHoldReleasedKey(): "ns/r/u"}; !maps.Equal(node.Annotations, want) {
		t.Errorf("annotations after release = %v, want %v", node.Annotations, want)
	}
	if !holdReleasedFor(node.Annotations, "ns/r/u") || holdReleasedFor(node.Annotations, "ns/other/v") {
		t.Error("the release record does not name exactly the run whose hold was released")
	}

	// KeepCordoned restores the recorded prior, and leaves a cordon alone when
	// a live burn-in stamps the node.
	run.Spec.OnFailure = &burninv1alpha1.FailurePolicy{}
	node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}
	applyFailureHold(node, run, false)
	if !node.Spec.Unschedulable {
		t.Fatal("KeepCordoned did not cordon")
	}
	node.Annotations[burninv1alpha1.AnnotationCordonOwnerKey()] = "ns/other/u2"
	node.Annotations[burninv1alpha1.AnnotationReleaseHoldKey()] = "x"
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
	o, err := h.r.preflight(context.Background(), run, &plan{Targets: []string{"no-such-node"}})
	if err != nil || o.failed() || len(o.ran) != 0 {
		t.Errorf("preflight with no spec = %+v, %v; want nothing run", o, err)
	}
	run.Spec.Preflight = &burninv1alpha1.PreflightSpec{}
	o, err = h.r.preflight(context.Background(), run, &plan{Targets: []string{"no-such-node"}})
	if err != nil || len(o.lines()) != 1 || !strings.Contains(o.lines()[0], "NodeExists") {
		t.Errorf("preflight = %+v, %v; want one NodeExists failure", o, err)
	}
}

// TestAMissingTargetIsNotCountedAsPassed (#1282): a run without spec.preflight
// and with drain mode Refuse runs only the occupancy check. On one existing and
// one missing target it passed on the one it read and names the other; on the
// missing target alone it read nothing, so it is not True.
func TestAMissingTargetIsNotCountedAsPassed(t *testing.T) {
	occupied := burninv1alpha1.PreflightConditionType(burninv1alpha1.PreflightOccupancyCheck)
	run := &burninv1alpha1.BurnInRun{}
	run.Spec.Target.Drain = &burninv1alpha1.DrainSpec{Mode: burninv1alpha1.DrainRefuse}
	h := newHarness(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})

	targets := []string{"node-a", "node-b"}
	o, err := h.r.preflight(context.Background(), run, &plan{Targets: targets})
	if err != nil || o.failed() {
		t.Fatalf("preflight = %+v, %v; want no failure", o, err)
	}
	h.r.applyPreflightConditions(run, o, len(targets))
	c := apimeta.FindStatusCondition(run.Status.Conditions, occupied)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != burninv1alpha1.ReasonPreflightCheckPassed ||
		!strings.HasPrefix(c.Message, "passed on 1 target(s)") || !strings.Contains(c.Message, "not compared on node-b (no Node of that name)") {
		t.Errorf("%s = %+v, want True, passed on 1 target(s), naming node-b", occupied, c)
	}

	run = &burninv1alpha1.BurnInRun{}
	run.Spec.Target.Drain = &burninv1alpha1.DrainSpec{Mode: burninv1alpha1.DrainRefuse}
	targets = []string{"node-b"}
	o, err = h.r.preflight(context.Background(), run, &plan{Targets: targets})
	if err != nil || o.failed() {
		t.Fatalf("preflight = %+v, %v; want no failure", o, err)
	}
	h.r.applyPreflightConditions(run, o, len(targets))
	if len(run.Status.Conditions) == 0 {
		t.Fatal("no pre-flight condition recorded for the occupancy check that ran")
	}
	for _, c := range run.Status.Conditions {
		if c.Status == metav1.ConditionTrue {
			t.Errorf("%s = %+v on a run whose only target has no Node; want no True pre-flight condition", c.Type, c)
		}
	}
	if c := apimeta.FindStatusCondition(run.Status.Conditions, occupied); c == nil ||
		c.Status != metav1.ConditionUnknown || c.Reason != burninv1alpha1.ReasonPreflightNoTargetRead ||
		!strings.Contains(c.Message, "node-b") {
		t.Errorf("%s = %+v, want Unknown/%s naming node-b", occupied, c, burninv1alpha1.ReasonPreflightNoTargetRead)
	}
}

// TestRefuseMissingTargetsIsOptIn (#1282 item 3): by default a run that does
// not ask for NodeExists is not refused for a target with no Node. An operator
// started with --refuse-missing-targets refuses it, with or without
// spec.preflight, unless the run skips NodeExists by name.
func TestRefuseMissingTargetsIsOptIn(t *testing.T) {
	exists := burninv1alpha1.PreflightConditionType(string(burninv1alpha1.PreflightNodeExists))
	h := newHarness(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
	newRun := func(pf *burninv1alpha1.PreflightSpec) *burninv1alpha1.BurnInRun {
		run := &burninv1alpha1.BurnInRun{}
		run.Spec.Target.Drain = &burninv1alpha1.DrainSpec{Mode: burninv1alpha1.DrainNone}
		run.Spec.Preflight = pf
		return run
	}
	targets := []string{"node-a", "node-b"}
	allButNodeExists := &burninv1alpha1.PreflightSpec{}
	for _, c := range burninv1alpha1.AllPreflightChecks {
		if c != burninv1alpha1.PreflightNodeExists {
			allButNodeExists.Skip = append(allButNodeExists.Skip, c)
		}
	}

	for _, tc := range []struct {
		name   string
		refuse bool
		pf     *burninv1alpha1.PreflightSpec
		want   metav1.ConditionStatus // "" when NodeExists must not run
	}{
		{"default, no spec.preflight", false, nil, ""},
		{"opted in, no spec.preflight", true, nil, metav1.ConditionFalse},
		{"opted in, the run skips NodeExists", true, &burninv1alpha1.PreflightSpec{
			Skip: []burninv1alpha1.PreflightCheck{burninv1alpha1.PreflightNodeExists}}, ""},
		{"opted in, the run skips every other check", true, allButNodeExists, metav1.ConditionFalse},
		{"default, the run asks for NodeExists", false, &burninv1alpha1.PreflightSpec{}, metav1.ConditionFalse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.r.RefuseMissingTargets = tc.refuse
			run := newRun(tc.pf)
			o, err := h.r.preflight(context.Background(), run, &plan{Targets: targets})
			if err != nil {
				t.Fatal(err)
			}
			h.r.applyPreflightConditions(run, o, len(targets))
			c := apimeta.FindStatusCondition(run.Status.Conditions, exists)
			if tc.want == "" {
				if c != nil || len(o.failures[string(burninv1alpha1.PreflightNodeExists)]) > 0 {
					t.Errorf("NodeExists ran (%+v); want it not run", c)
				}
				if tc.pf == nil && o.failed() {
					t.Errorf("the run is refused (%v); want it admitted, as before", o.lines())
				}
				return
			}
			if len(o.failures[string(burninv1alpha1.PreflightNodeExists)]) == 0 || !o.failed() || c == nil || c.Status != tc.want || !strings.Contains(c.Message, "node-b") ||
				strings.Contains(c.Message, "node-a") {
				t.Errorf("%s = %+v, failed=%v; want %s naming node-b alone and the run refused", exists, c, o.failed(), tc.want)
			}
		})
	}

	// Opted in, a run whose targets all exist passes NodeExists and is not refused.
	h.r.RefuseMissingTargets = true
	run := newRun(nil)
	o, err := h.r.preflight(context.Background(), run, &plan{Targets: []string{"node-a"}})
	if err != nil || o.failed() {
		t.Fatalf("preflight = %+v, %v; want no failure", o, err)
	}
	h.r.applyPreflightConditions(run, o, 1)
	if c := apimeta.FindStatusCondition(run.Status.Conditions, exists); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("%s = %+v, want True", exists, c)
	}
}

// podNodeNameIndex lets the fake client serve the spec.nodeName field selector
// the drain lists by, which a real apiserver serves natively.
func podNodeNameIndex(obj client.Object) []string {
	return []string{obj.(*corev1.Pod).Spec.NodeName}
}

// TestTheReleaseRecordIsABoundedOrderedSet: releases add to the record rather
// than replace it, a repeat moves to the newest slot, the oldest entry goes at
// the cap, and the single-run value an earlier version wrote still reads.
func TestTheReleaseRecordIsABoundedOrderedSet(t *testing.T) {
	key := burninv1alpha1.AnnotationHoldReleasedKey()
	ann := map[string]string{key: "ns/old/u0"} // earlier version: one run id
	if !holdReleasedFor(ann, "ns/old/u0") {
		t.Fatal("the single-run value from an earlier version no longer reads")
	}
	recordHoldReleased(ann, "ns/a/u1")
	recordHoldReleased(ann, "ns/b/u2")
	recordHoldReleased(ann, "ns/a/u1")
	if want := "ns/old/u0,ns/b/u2,ns/a/u1"; ann[key] != want {
		t.Fatalf("record = %q, want %q", ann[key], want)
	}
	for i := 0; i < maxHoldReleased+3; i++ {
		recordHoldReleased(ann, fmt.Sprintf("ns/r%d/u", i))
	}
	if n := len(heldReleasedRuns(ann)); n != maxHoldReleased {
		t.Fatalf("record holds %d runs, want the cap %d", n, maxHoldReleased)
	}
	if holdReleasedFor(ann, "ns/old/u0") || !holdReleasedFor(ann, fmt.Sprintf("ns/r%d/u", maxHoldReleased+2)) {
		t.Errorf("the cap did not drop the oldest and keep the newest: %q", ann[key])
	}
}
