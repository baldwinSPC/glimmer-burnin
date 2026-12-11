package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
