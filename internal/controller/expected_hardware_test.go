package controller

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

func nodeFingerprintWithHCA(node string, nics ...burninv1alpha1.NICInfo) *burninv1alpha1.NodeFingerprint {
	return &burninv1alpha1.NodeFingerprint{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: fingerprintName(node)},
		Spec:       burninv1alpha1.NodeFingerprintSpec{NodeName: node},
		Status:     burninv1alpha1.NodeFingerprintStatus{NICs: nics},
	}
}

// A fabric skip on a node whose fingerprint records an RDMA device is a fault.
func TestPair_SkipOnANodeThatCarriesAnHCAIsAFailNotASkip(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		pairTest("ib"),
		profile("fabric", nil, false, testRef("ib")),
		pairRun("run1", "fabric", "spark-a", "spark-b"),
		nodeFingerprintWithHCA("spark-a", burninv1alpha1.NICInfo{Name: "enp1s0f0", RDMADevice: "rocep1s0f0"}),
	)
	h.r.FingerprintNamespace = "burnin"
	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pairPod("run1", pairRoleServer), 2, "IB_WRITE_BW_SKIP: this node has no RDMA device\n", "Completed")
	h.reconcileUntilSettled("run1")

	run := h.run("run1")
	res := run.Status.Results[0]
	if res.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("phase = %q, want Failed: %s", res.Phase, res.Message)
	}
	for _, want := range []string{ReasonExpectedHardwareAbsent, "spark-a", "rocep1s0f0", "no RDMA device"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message %q does not mention %q", res.Message, want)
		}
	}
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Errorf("run phase = %q, want Failed", run.Status.Phase)
	}
}

// Nothing contradicts the skip, so it stays one: no fingerprint at all, a
// fingerprint with no RDMA NIC, or no fingerprint namespace configured.
func TestPair_SkipStaysASkipWhenNothingSaysTheNodeHasAnHCA(t *testing.T) {
	cases := map[string]struct {
		ns  string
		fps []*burninv1alpha1.NodeFingerprint
	}{
		"no fingerprint":           {ns: "burnin"},
		"fingerprint without RDMA": {ns: "burnin", fps: []*burninv1alpha1.NodeFingerprint{nodeFingerprintWithHCA("spark-a", burninv1alpha1.NICInfo{Name: "eth0"})}},
		"namespace not configured": {ns: "", fps: []*burninv1alpha1.NodeFingerprint{nodeFingerprintWithHCA("spark-a", burninv1alpha1.NICInfo{Name: "e", RDMADevice: "mlx5_0"})}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newPairHarness(t)
			for _, fp := range c.fps {
				if err := h.c.Create(context.Background(), fp); err != nil {
					t.Fatal(err)
				}
			}
			h.r.FingerprintNamespace = c.ns
			h.reconcile("run1")
			h.reconcile("run1")
			h.finishPod(h.pairPod("run1", pairRoleServer), 2, "IB_WRITE_BW_SKIP: this node has no RDMA device\n", "Completed")
			h.reconcileUntilSettled("run1")
			if got := h.run("run1").Status.Results[0].Phase; got != burninv1alpha1.RunSkipped {
				t.Errorf("phase = %q, want Skipped", got)
			}
		})
	}
}

// gpudirect-rdma skips for architectural reasons on nodes that do have an HCA,
// and a Node-scope fabric test skips because it has no role; neither is
// contradicted by the fingerprint.
func TestSkipContradiction_OnlyAppliesToFabricKindsInAPair(t *testing.T) {
	for _, tc := range []struct {
		kind  burninv1alpha1.TestKind
		scope burninv1alpha1.TestScope
		want  bool
	}{
		{burninv1alpha1.KindIBWriteBW, burninv1alpha1.ScopePair, true},
		{burninv1alpha1.KindFabricSoak, burninv1alpha1.ScopePair, true},
		{burninv1alpha1.KindGPUDirect, burninv1alpha1.ScopePair, false},
		{burninv1alpha1.KindIBWriteBW, burninv1alpha1.ScopeNode, false},
		{burninv1alpha1.KindMemoryBW, burninv1alpha1.ScopeNode, false},
	} {
		var pt plannedTest
		pt.Spec.Kind, pt.Spec.Scope = tc.kind, tc.scope
		if got := rdmaKindNeedsDevice(pt); got != tc.want {
			t.Errorf("%s/%s: got %v, want %v", tc.kind, tc.scope, got, tc.want)
		}
	}
}

func ptrInt32(v int32) *int32 { return &v }

// The probe's PCI hcaCount is evidence on its own, with no RDMA label.
func TestPair_SkipIsAFailWhenTheProbeCountedAnHCA(t *testing.T) {
	fp := nodeFingerprintWithHCA("spark-b")
	fp.Status.PCI = &burninv1alpha1.PCIObservation{HCACount: ptrInt32(2)}
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		pairTest("ib"),
		profile("fabric", nil, false, testRef("ib")),
		pairRun("run1", "fabric", "spark-a", "spark-b"),
		fp,
	)
	h.r.FingerprintNamespace = "burnin"
	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pairPod("run1", pairRoleServer), 2, "IB_WRITE_BW_SKIP: this node has no RDMA device\n", "Completed")
	h.reconcileUntilSettled("run1")
	res := h.run("run1").Status.Results[0]
	if res.Phase != burninv1alpha1.RunFailed || !strings.Contains(res.Message, "hcaCount") {
		t.Fatalf("phase = %q, message %q; want Failed naming the probe's hcaCount", res.Phase, res.Message)
	}
}

// applicability: IfPresent keeps the skip even when the fingerprint says the node has an HCA.
func TestPair_IfPresentApplicabilityKeepsTheSkip(t *testing.T) {
	pt := pairTest("ib")
	pt.Spec.Applicability = burninv1alpha1.ApplicabilityIfPresent
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		pt,
		profile("fabric", nil, false, testRef("ib")),
		pairRun("run1", "fabric", "spark-a", "spark-b"),
		nodeFingerprintWithHCA("spark-a", burninv1alpha1.NICInfo{Name: "e", RDMADevice: "mlx5_0"}),
	)
	h.r.FingerprintNamespace = "burnin"
	h.reconcile("run1")
	h.reconcile("run1")
	h.finishPod(h.pairPod("run1", pairRoleServer), 2, "IB_WRITE_BW_SKIP: this node has no RDMA device\n", "Completed")
	h.reconcileUntilSettled("run1")
	if got := h.run("run1").Status.Results[0].Phase; got != burninv1alpha1.RunSkipped {
		t.Errorf("phase = %q, want Skipped under IfPresent", got)
	}
}

func expectedHardwareProbeTest() *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "probe"},
		Spec: burninv1alpha1.BurnInTestSpec{Kind: burninv1alpha1.KindFingerprintProbe, Scope: burninv1alpha1.ScopeNode,
			Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/fingerprint-probe:v1"}},
	}
}

func runProbe(t *testing.T, allocatable int, stdout string) *burninv1alpha1.NodeFingerprint {
	t.Helper()
	node := gb10Node("spark-a")
	if allocatable >= 0 {
		node.Status.Allocatable = corev1.ResourceList{"nvidia.com/gpu": *resource.NewQuantity(int64(allocatable), resource.DecimalSI)}
	}
	h := newHarness(t, node, expectedHardwareProbeTest(),
		profile("p", nil, false, testRef("probe")),
		newRun("run1", "p", "spark-a"),
		nodeFingerprintWithHCA("spark-a"))
	h.r.FingerprintNamespace = "burnin"
	h.reconcile("run1")
	h.reconcile("run1")
	if h.pods("run1")["spark-a"] == nil {
		t.Fatalf("no pod: %+v", h.run("run1").Status)
	}
	h.finishPod(h.pods("run1")["spark-a"], 0, stdout, "Completed")
	h.reconcileUntilSettled("run1")
	var fp burninv1alpha1.NodeFingerprint
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: fingerprintName("spark-a")}, &fp); err != nil {
		t.Fatal(err)
	}
	return &fp
}

func TestProbeCountsAreRecordedAndCrossCheckedAgainstAllocatable(t *testing.T) {
	fp := runProbe(t, 1, "acceleratorCount=2\nhcaCount=1\n")
	if fp.Status.PCI == nil || fp.Status.PCI.AcceleratorCount == nil || *fp.Status.PCI.AcceleratorCount != 2 ||
		fp.Status.PCI.HCACount == nil || *fp.Status.PCI.HCACount != 1 {
		t.Fatalf("PCI observation = %+v", fp.Status.PCI)
	}
	c := meta.FindStatusCondition(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintAcceleratorCountMismatch)
	if c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "2") || !strings.Contains(c.Message, "advertises 1") {
		t.Errorf("condition = %+v, want True naming both counts", c)
	}

	fp = runProbe(t, 2, "acceleratorCount=2\nhcaCount=0\n")
	if c := meta.FindStatusCondition(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintAcceleratorCountMismatch); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("agreeing counts: condition = %+v, want False", c)
	}

	// n/a is not zero: nothing to compare, and no count recorded.
	fp = runProbe(t, 2, "acceleratorCount=n/a\nhcaCount=0\n")
	if fp.Status.PCI == nil || fp.Status.PCI.AcceleratorCount != nil {
		t.Errorf("an n/a count was recorded as %+v", fp.Status.PCI)
	}
	if c := meta.FindStatusCondition(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintAcceleratorCountMismatch); c == nil || c.Status != metav1.ConditionUnknown {
		t.Errorf("unmeasurable count: condition = %+v, want Unknown", c)
	}
}

// A node that advertises no accelerator resource has no device plugin; comparing
// its PCI count with an absent advertisement would raise a mismatch on every such node.
func TestNoDevicePluginIsUnknownNotAMismatch(t *testing.T) {
	fp := runProbe(t, -1, "acceleratorCount=2\nhcaCount=0\n")
	c := meta.FindStatusCondition(fp.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintAcceleratorCountMismatch)
	if c == nil || c.Status != metav1.ConditionUnknown || c.Reason != "NoDevicePlugin" {
		t.Errorf("condition = %+v, want Unknown/NoDevicePlugin", c)
	}
	if fp.Status.PCI == nil || fp.Status.PCI.AcceleratorCount == nil || *fp.Status.PCI.AcceleratorCount != 2 {
		t.Errorf("the PCI count must still be recorded: %+v", fp.Status.PCI)
	}
}
