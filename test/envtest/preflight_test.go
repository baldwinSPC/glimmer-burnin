package envtest

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Every pre-flight check (#632) against a real apiserver, through the shipped
// RBAC: each one, failing alone, refuses the run before anything is held and
// is reported as its own False condition while every other check is True; and
// a fleet that passes them all runs to completion.

const (
	preflightGPU  corev1.ResourceName = "nvidia.com/gpu"
	preflightRDMA corev1.ResourceName = "rdma/rdma_shared_device_a"
)

// preflightNode is a target every check passes on: Ready, correctly labelled,
// one accelerator and one RDMA device allocatable, and a fingerprint in ns
// recording one nvidia accelerator.
func preflightNode(t *testing.T, ns, suffix string) string {
	t.Helper()
	name := nodeName(t, suffix)
	newNode(t, name)
	node := getNode(t, name)
	devices := corev1.ResourceList{preflightGPU: resource.MustParse("1"), preflightRDMA: resource.MustParse("1")}
	node.Status.Capacity = devices
	node.Status.Allocatable = devices
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := admin.Status().Update(context.Background(), node); err != nil {
		t.Fatalf("set status of %s: %v", name, err)
	}
	fp := &burninv1alpha1.NodeFingerprint{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	create(t, fp)
	fp.Status.GPUs = []burninv1alpha1.GPUInfo{{Index: 0, Vendor: "nvidia"}}
	if err := admin.Status().Update(context.Background(), fp); err != nil {
		t.Fatalf("set fingerprint of %s: %v", name, err)
	}
	return name
}

// preflightSuite creates a profile of one Node-scope test asking for an
// accelerator and one Pair-scope test asking for an RDMA device whose image is
// declared for nvidia only, and a run over both nodes with every check on.
func preflightSuite(t *testing.T, ns string, nodes []string) {
	t.Helper()
	one := resource.MustParse("1")
	create(t,
		customTest(ns, "smoke", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Resources.Limits = corev1.ResourceList{preflightGPU: one}
		}),
		customTest(ns, "fabric", func(bt *burninv1alpha1.BurnInTest) {
			bt.Spec.Scope = burninv1alpha1.ScopePair
			bt.Spec.Runner.Image = ""
			bt.Spec.Runner.ImagesByVendor = []burninv1alpha1.VendorImage{{Vendor: "nvidia", Image: "registry.invalid/fabric:v1"}}
			bt.Spec.Resources.Limits = corev1.ResourceList{preflightRDMA: one}
		}),
		profile(ns, "acceptance", nil,
			burninv1alpha1.ProfileTest{TestRef: "smoke"},
			burninv1alpha1.ProfileTest{TestRef: "fabric"}),
		runFor(ns, "run", "acceptance", nodes, func(r *burninv1alpha1.BurnInRun) {
			r.Spec.Preflight = &burninv1alpha1.PreflightSpec{}
			r.Spec.MaxConcurrentNodes = int32p(2)
		}),
	)
}

// keyOf is a fingerprint's key: preflightNode names it after its node.
func keyOf(ns, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: ns, Name: name}
}

func allPreflightChecks() []string {
	out := []string{burninv1alpha1.PreflightOccupancyCheck}
	for _, c := range burninv1alpha1.AllPreflightChecks {
		out = append(out, string(c))
	}
	return out
}

// TestEachPreflightCheckRefusesOnItsOwnCondition: one fault per case, on one
// of the two nodes. The run is refused with nothing held, the failing check's
// condition is False naming that node, and every other check's is True — so a
// condition reports its own check, not the run's.
func TestEachPreflightCheckRefusesOnItsOwnCondition(t *testing.T) {
	setAllocatable := func(t *testing.T, name string, list corev1.ResourceList) {
		node := getNode(t, name)
		node.Status.Capacity = list
		node.Status.Allocatable = list
		if err := admin.Status().Update(context.Background(), node); err != nil {
			t.Fatalf("set allocatable of %s: %v", name, err)
		}
	}
	for _, tc := range []struct {
		check string
		// breakNode makes the check fail on `bad`; ns is the run's namespace.
		breakNode func(t *testing.T, ns, bad string)
		// missing is a target that does not exist, used in place of bad.
		missing bool
	}{
		{check: "NodeExists", missing: true},
		{check: "NodeReady", breakNode: func(t *testing.T, _, bad string) {
			node := getNode(t, bad)
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
			if err := admin.Status().Update(context.Background(), node); err != nil {
				t.Fatal(err)
			}
		}},
		{check: "HostnameLabel", breakNode: func(t *testing.T, _, bad string) {
			node := getNode(t, bad)
			node.Labels[corev1.LabelHostname] = "someone-else"
			if err := admin.Update(context.Background(), node); err != nil {
				t.Fatal(err)
			}
		}},
		{check: "NotHeld", breakNode: func(t *testing.T, _, bad string) {
			node := getNode(t, bad)
			if node.Annotations == nil {
				node.Annotations = map[string]string{}
			}
			node.Annotations[burninv1alpha1.AnnotationFailureHoldKey()] = `{"run":"other/old/u1","action":"KeepCordoned"}`
			if err := admin.Update(context.Background(), node); err != nil {
				t.Fatal(err)
			}
		}},
		{check: "DevicesAllocatable", breakNode: func(t *testing.T, _, bad string) {
			// The node advertises its one accelerator time-sliced, under a
			// name the test does not ask for. Still one accelerator — so
			// DeviceCount agrees with the fingerprint — but none the test's
			// pod could be scheduled against.
			setAllocatable(t, bad, corev1.ResourceList{
				"nvidia.com/gpu.shared": resource.MustParse("1"),
				preflightRDMA:           resource.MustParse("1"),
			})
		}},
		{check: "FabricPrerequisites", breakNode: func(t *testing.T, _, bad string) {
			setAllocatable(t, bad, corev1.ResourceList{preflightGPU: resource.MustParse("1")})
		}},
		{check: "DeviceCount", breakNode: func(t *testing.T, ns, bad string) {
			// The fingerprint recorded two accelerators; the node now
			// advertises one. The test still fits in one, so only the count
			// disagrees.
			var fp burninv1alpha1.NodeFingerprint
			if err := admin.Get(context.Background(), keyOf(ns, bad), &fp); err != nil {
				t.Fatal(err)
			}
			fp.Status.GPUs = append(fp.Status.GPUs, burninv1alpha1.GPUInfo{Index: 1, Vendor: "nvidia"})
			if err := admin.Status().Update(context.Background(), &fp); err != nil {
				t.Fatal(err)
			}
		}},
		{check: "ImagesResolve", breakNode: func(t *testing.T, ns, bad string) {
			// An AMD node: the fabric test declares an image for nvidia only
			// and kind Custom has no default.
			var fp burninv1alpha1.NodeFingerprint
			if err := admin.Get(context.Background(), keyOf(ns, bad), &fp); err != nil {
				t.Fatal(err)
			}
			fp.Status.GPUs[0].Vendor = "amd"
			if err := admin.Status().Update(context.Background(), &fp); err != nil {
				t.Fatal(err)
			}
		}},
		{check: "NodeOccupied", breakNode: func(t *testing.T, ns, bad string) {
			tenantPod(t, ns, "tenant", bad)
		}},
	} {
		t.Run(tc.check, func(t *testing.T) {
			ns := newNamespace(t)
			good := preflightNode(t, ns, "pf-good")
			var bad string
			nodes := []string{good}
			if tc.missing {
				bad = nodeName(t, "pf-typo")
			} else {
				bad = preflightNode(t, ns, "pf-bad")
				tc.breakNode(t, ns, bad)
			}
			nodes = append(nodes, bad)
			preflightSuite(t, ns, nodes)

			d := newDriver(t, ns)
			d.reconcilerOver(asShippedServiceAccount(t))
			d.r.FingerprintNamespace = ns
			run := d.run("run", 10)

			if run.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error: %s", run.Status.Phase, summarise(run))
			}
			c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionRunAdmitted)
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonPreflightFailed ||
				!strings.Contains(c.Message, burninv1alpha1.PreflightConditionType(tc.check)) {
				t.Errorf("Admitted = %+v, want False/%s pointing at %s", c, burninv1alpha1.ReasonPreflightFailed,
					burninv1alpha1.PreflightConditionType(tc.check))
			}
			for _, check := range allPreflightChecks() {
				pc := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.PreflightConditionType(check))
				if pc == nil {
					t.Errorf("no condition for check %s", check)
					continue
				}
				if check == tc.check {
					if pc.Status != metav1.ConditionFalse || pc.Reason != burninv1alpha1.ReasonPreflightCheckFailed ||
						!strings.Contains(pc.Message, bad+": "+check) || strings.Contains(pc.Message, good+":") {
						t.Errorf("%s = %+v, want False naming %s only", pc.Type, pc, bad)
					}
					continue
				}
				if pc.Status != metav1.ConditionTrue {
					t.Errorf("%s = %+v, want True: the fault was for %s alone", pc.Type, pc, tc.check)
				}
				// A target with no Node is read by NodeExists alone: every
				// other check passed on the one target it read and names the
				// missing one (#1282).
				if tc.missing && (!strings.HasPrefix(pc.Message, "passed on 1 target(s)") ||
					!strings.Contains(pc.Message, bad+" (no Node of that name)")) {
					t.Errorf("%s = %+v, want passed on 1 target(s), naming %s", pc.Type, pc, bad)
				}
			}
			if len(run.Status.Results) != 1 || run.Status.Results[0].Name != burninv1alpha1.SyntheticResultAdmission ||
				!strings.Contains(run.Status.Results[0].Message, bad+": "+tc.check) {
				t.Errorf("results = %s, want one admission result naming %s: %s", summarise(run), bad, tc.check)
			}
			for _, f := range run.Finalizers {
				if f == burninv1alpha1.FinalizerCordonCleanup {
					t.Error("a refused run carries the cordon finalizer")
				}
			}
			if pods := d.pods("run"); len(pods) != 0 {
				t.Errorf("a refused run created %d pod(s)", len(pods))
			}
			if tc.missing {
				assertFullyReleased(t, run, good)
			} else {
				assertFullyReleased(t, run, good, bad)
			}
		})
	}
}

// TestAFleetThatPassesEveryPreflightCheckRuns: the same suite on two healthy,
// fingerprinted nodes passes every check — each recorded True — and then runs
// both tests to Passed.
func TestAFleetThatPassesEveryPreflightCheckRuns(t *testing.T) {
	ns := newNamespace(t)
	a, b := preflightNode(t, ns, "pf-a"), preflightNode(t, ns, "pf-b")
	preflightSuite(t, ns, []string{a, b})

	d := newDriver(t, ns)
	d.script("", script{stdout: "miscompares=0\nbandwidthGbps=99.61\n"})
	d.reconcilerOver(asShippedServiceAccount(t))
	d.r.FingerprintNamespace = ns
	run := d.run("run", 80)

	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	for _, check := range allPreflightChecks() {
		pc := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.PreflightConditionType(check))
		if pc == nil || pc.Status != metav1.ConditionTrue || pc.Reason != burninv1alpha1.ReasonPreflightCheckPassed {
			t.Errorf("%s condition = %+v, want True/%s", check, pc, burninv1alpha1.ReasonPreflightCheckPassed)
			continue
		}
		if strings.Contains(pc.Message, "not compared") {
			t.Errorf("%s passed without looking at every node: %s", pc.Type, pc.Message)
		}
	}
	assertFullyReleased(t, run, a, b)
}
