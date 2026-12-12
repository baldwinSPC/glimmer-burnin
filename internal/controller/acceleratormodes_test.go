package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// ─── Recording modes on the NodeFingerprint ──────────────────────────────────

func modeResult(name string, kind burninv1alpha1.TestKind, node string, finished time.Time, metrics map[string]string) burninv1alpha1.TestResult {
	at := metav1.NewTime(finished)
	return burninv1alpha1.TestResult{
		Name: name, Kind: kind, Scope: burninv1alpha1.ScopeNode, Phase: burninv1alpha1.RunPassed,
		Nodes: []string{node}, FinishedAt: &at, Metrics: metrics,
	}
}

func runWithResults(name string, results ...burninv1alpha1.TestResult) *burninv1alpha1.BurnInRun {
	r := newRun(name, "p", "node-a")
	r.Status.Results = results
	return r
}

func TestModesAreReadFromHostHealthAndFingerprintProbeResults(t *testing.T) {
	t0 := time.Unix(1750000000, 0).UTC()
	runs := []burninv1alpha1.BurnInRun{
		*runWithResults("old",
			modeResult("hh", burninv1alpha1.KindHostHealth, "node-a", t0, map[string]string{
				"migMode": "disabled", "ccMode": "off", "virtualizationMode": "none",
			})),
		*runWithResults("new",
			modeResult("hh", burninv1alpha1.KindHostHealth, "node-a", t0.Add(time.Hour), map[string]string{
				"migMode": "disabled+enabled", "ccMode": "garbage",
			}),
			modeResult("fp", burninv1alpha1.KindFingerprintProbe, "node-a", t0.Add(time.Hour), map[string]string{
				"acceleratorComputePartitions": "cpx,cpx,none",
				"acceleratorMemoryPartitions":  "nps4,unknown",
			}),
			// Another node's result is not this node's mode.
			modeResult("other", burninv1alpha1.KindHostHealth, "node-b", t0.Add(2*time.Hour), map[string]string{
				"migMode": "enabled",
			})),
	}
	got := observeAcceleratorModes(nil, runs, "node-a")
	if got == nil {
		t.Fatal("no modes recorded")
	}
	if got.MIG != "disabled+enabled" {
		t.Errorf("MIG = %q: the newest reading wins", got.MIG)
	}
	if got.CC != "off" {
		t.Errorf("CC = %q: a value outside the vocabulary is not a reading, so the older one stands", got.CC)
	}
	if got.Virtualization != "none" || got.ComputePartition != "cpx" {
		t.Errorf("virtualization %q, computePartition %q", got.Virtualization, got.ComputePartition)
	}
	if got.MemoryPartition != "" {
		t.Errorf("MemoryPartition = %q: one unreadable device makes the dimension unknown", got.MemoryPartition)
	}
	if got.ObservedAt == nil || !got.ObservedAt.Time.Equal(t0.Add(time.Hour)) {
		t.Errorf("ObservedAt = %v", got.ObservedAt)
	}
	if strings.Join(got.Sources, ",") != "burnin/new/fp,burnin/new/hh,burnin/old/hh" {
		t.Errorf("Sources = %v", got.Sources)
	}
}

// A run being garbage-collected is not the node changing mode.
func TestRecordedModesOutliveTheRunsTheyCameFrom(t *testing.T) {
	prev := &burninv1alpha1.ObservedAcceleratorModes{MIG: "enabled", Sources: []string{"burnin/gone/hh"}}
	got := observeAcceleratorModes(prev, nil, "node-a")
	if got == nil || got.MIG != "enabled" {
		t.Errorf("modes = %+v, want the previous recording kept", got)
	}
	if observeAcceleratorModes(nil, nil, "node-a") != nil {
		t.Error("a node no runner has read records nothing")
	}
}

func TestNodeFingerprintRecordsModesOutsideTheDigest(t *testing.T) {
	node := gb10Node("node-a")
	h := newNFPHarness(t, node)
	h.reconcile("node-a")
	before := h.fingerprint("node-a")
	if before.Status.AcceleratorModes != nil {
		t.Fatalf("modes recorded with no run: %+v", before.Status.AcceleratorModes)
	}

	run := runWithResults("r1", modeResult("hh", burninv1alpha1.KindHostHealth, "node-a", h.nowVal,
		map[string]string{"migMode": "enabled", "computePartition": "spx"}))
	if err := h.c.Create(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if reqs := h.r.nodesForRunModes(context.Background(), run); len(reqs) != 1 || reqs[0].Name != "node-a" {
		t.Errorf("a finished host-health result does not wake its node's fingerprint: %v", reqs)
	}
	h.reconcile("node-a")
	after := h.fingerprint("node-a")
	m := after.Status.AcceleratorModes
	if m == nil || m.MIG != "enabled" || m.ComputePartition != "spx" {
		t.Fatalf("modes = %+v", m)
	}
	if after.Status.Digest != before.Status.Digest {
		t.Errorf("recording a mode changed the digest (%s → %s); modes are deliberately outside it",
			before.Status.Digest, after.Status.Digest)
	}
	if c := meta.FindStatusCondition(after.Status.Conditions, burninv1alpha1.ConditionNodeFingerprintDrifted); c != nil && c.Status == metav1.ConditionTrue {
		t.Error("recording a mode raised drift")
	}
}

// ─── Plan-time refusal ────────────────────────────────────────────────────────

func gpuSmokeTest(name string) *burninv1alpha1.BurnInTest {
	t := smokeTest(name)
	t.Spec.Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	return t
}

func fingerprintWithModes(node string, m *burninv1alpha1.ObservedAcceleratorModes) *burninv1alpha1.NodeFingerprint {
	return &burninv1alpha1.NodeFingerprint{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: fingerprintName(node)},
		Spec:       burninv1alpha1.NodeFingerprintSpec{NodeName: node},
		Status:     burninv1alpha1.NodeFingerprintStatus{AcceleratorModes: m},
	}
}

func modeHarness(t *testing.T, prof *burninv1alpha1.BurnInProfile, objs ...client.Object) *harness {
	t.Helper()
	all := append([]client.Object{gb10Node("node-a"), gb10Node("node-b"), gpuSmokeTest("smoke"), prof,
		withNodeCap(newRun("r", prof.Name, "node-a", "node-b"), 2)}, objs...)
	h := newHarness(t, all...)
	h.r.FingerprintNamespace = "burnin"
	return h
}

func modesCondition(run *burninv1alpha1.BurnInRun) *metav1.Condition {
	return meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionAcceleratorModesVerified)
}

func TestAnUndeclaredModeRefusesTheRunNamingNodeAndMode(t *testing.T) {
	h := modeHarness(t, profile("p", nil, false, testRef("smoke")),
		fingerprintWithModes("node-a", &burninv1alpha1.ObservedAcceleratorModes{MIG: "disabled"}),
		fingerprintWithModes("node-b", &burninv1alpha1.ObservedAcceleratorModes{MIG: "enabled", ComputePartition: "cpx"}))
	h.reconcileUntilSettled("r")
	run := h.run("r")

	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error — an undeclared mode is neither a pass nor a hardware failure", run.Status.Phase)
	}
	if pods := h.allPods("r"); len(pods) != 0 {
		t.Errorf("%d pod(s) created for a refused run", len(pods))
	}
	if cordoned := h.cordonedNodes(); len(cordoned) != 0 {
		t.Errorf("a refused run cordoned %v", cordoned)
	}
	cond := h.admissionCondition("r")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != burninv1alpha1.ReasonAcceleratorModeUndeclared {
		t.Fatalf("Admitted condition = %+v", cond)
	}
	for _, want := range []string{"node-b", "mig:enabled", "computePartition:cpx", "spec.acceleratorModes"} {
		if !strings.Contains(cond.Message, want) {
			t.Errorf("refusal does not name %q: %s", want, cond.Message)
		}
	}
	if strings.Contains(cond.Message, "node-a ") {
		t.Errorf("node-a is in the default mode and must not be named: %s", cond.Message)
	}
	var synthetic bool
	for _, r := range run.Status.Results {
		if r.Name == burninv1alpha1.SyntheticResultAdmission && r.Phase == burninv1alpha1.RunError {
			synthetic = true
		}
	}
	if !synthetic {
		t.Errorf("no Error result records the refusal: %+v", run.Status.Results)
	}
}

func TestADeclaredModeIsAdmittedAndPassedToHostHealth(t *testing.T) {
	prof := profile("p", nil, false, testRef("smoke"), testRef("health"))
	prof.Spec.AcceleratorModes = &burninv1alpha1.AcceleratorModePolicy{MIG: []string{"enabled", "disabled"}, ComputePartition: []string{"any"}}
	h := modeHarness(t, prof, healthTest("health"),
		fingerprintWithModes("node-a", &burninv1alpha1.ObservedAcceleratorModes{MIG: "enabled"}),
		fingerprintWithModes("node-b", &burninv1alpha1.ObservedAcceleratorModes{MIG: "disabled+enabled", ComputePartition: "cpx"}))
	h.reconcile("r")
	run := h.run("r")
	if run.Status.Phase == burninv1alpha1.RunError {
		t.Fatalf("a declared mode was refused: %+v", h.admissionCondition("r"))
	}
	if c := modesCondition(run); c == nil || c.Status != metav1.ConditionTrue || c.Reason != burninv1alpha1.ReasonModesAccepted {
		t.Errorf("%s condition = %+v", burninv1alpha1.ConditionAcceleratorModesVerified, c)
	}
	p, pinned, err := loadPlan(run)
	if err != nil || !pinned {
		t.Fatalf("plan not pinned: %v", err)
	}
	want := "mig=enabled|disabled,computePartition=spx|dpx|tpx|qpx|cpx"
	for _, pt := range p.Tests {
		var got string
		if pt.Spec.Runner != nil {
			for _, e := range pt.Spec.Runner.Env {
				if e.Name == contract.EnvAcceleratorModes {
					got = e.Value
				}
			}
		}
		switch pt.Spec.Kind {
		case burninv1alpha1.KindHostHealth:
			if got != want {
				t.Errorf("host-health got %s=%q, want %q", contract.EnvAcceleratorModes, got, want)
			}
		default:
			if got != "" {
				t.Errorf("%s got %s although it does not read it", pt.Name, contract.EnvAcceleratorModes)
			}
		}
	}
	// The stored BurnInTest is untouched: the env went into the plan's copy.
	var stored burninv1alpha1.BurnInTest
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "burnin", Name: "health"}, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Spec.Runner != nil && len(stored.Spec.Runner.Env) != 0 {
		t.Errorf("rendering the policy edited the stored BurnInTest: %+v", stored.Spec.Runner.Env)
	}
}

// Absence is not a declaration: a node with no recorded mode is admitted, and
// the run says the check could not judge it.
func TestATargetWithNoRecordedModeIsAdmittedAndReported(t *testing.T) {
	h := modeHarness(t, profile("p", nil, false, testRef("smoke")),
		fingerprintWithModes("node-a", &burninv1alpha1.ObservedAcceleratorModes{MIG: "disabled"}))
	h.reconcile("r")
	run := h.run("r")
	if run.Status.Phase == burninv1alpha1.RunError {
		t.Fatalf("an unrecorded node was refused: %+v", h.admissionCondition("r"))
	}
	c := modesCondition(run)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != burninv1alpha1.ReasonModesNotRecorded {
		t.Fatalf("%s condition = %+v", burninv1alpha1.ConditionAcceleratorModesVerified, c)
	}
	if !strings.Contains(c.Message, "node-b") || strings.Contains(c.Message, "node-a") {
		t.Errorf("condition should name node-b only: %s", c.Message)
	}
}

// A profile that touches no accelerator is not judged on one: a TCP test on a
// MIG node measures what it always does.
func TestAProfileWithoutAcceleratorsIsNotCheckedForModes(t *testing.T) {
	tcp := &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "tcp"},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind: burninv1alpha1.KindDiskIO, Scope: burninv1alpha1.ScopeNode,
		},
	}
	h := modeHarness(t, profile("p", nil, false, testRef("tcp")), tcp,
		fingerprintWithModes("node-a", &burninv1alpha1.ObservedAcceleratorModes{MIG: "enabled"}))
	h.reconcile("r")
	run := h.run("r")
	if run.Status.Phase == burninv1alpha1.RunError {
		t.Fatalf("a profile with no accelerator test was refused for an accelerator mode: %+v", h.admissionCondition("r"))
	}
	if c := modesCondition(run); c != nil {
		t.Errorf("mode condition written for a profile the check does not apply to: %+v", c)
	}
}

func TestATestEnvDisagreeingWithTheProfileIsRefused(t *testing.T) {
	health := healthTest("health")
	health.Spec.Runner = &burninv1alpha1.RunnerSpec{Env: []corev1.EnvVar{{Name: contract.EnvAcceleratorModes, Value: "mig=enabled"}}}
	tests := []plannedTest{{Name: "health", Spec: health.Spec}}

	if _, err := renderModePolicy(profile("p", nil, false), tests); err == nil ||
		!strings.Contains(err.Error(), "spec.acceleratorModes") {
		t.Errorf("a test env declaring a mode the profile does not was accepted: %v", err)
	}
	agreeing := profile("p", nil, false)
	agreeing.Spec.AcceleratorModes = &burninv1alpha1.AcceleratorModePolicy{MIG: []string{"enabled"}}
	if _, err := renderModePolicy(agreeing, tests); err != nil {
		t.Errorf("an env that says what the profile says was refused: %v", err)
	}
}

func TestProfileModePolicyMatchesTheContract(t *testing.T) {
	prof := profile("p", nil, false)
	prof.Spec.AcceleratorModes = &burninv1alpha1.AcceleratorModePolicy{CC: []string{"on"}, MemoryPartition: []string{"nps4", "nps1"}}
	p, err := profileModePolicy(prof)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := contract.ParseAcceleratorModePolicy("cc=on,memoryPartition=nps1|nps4")
	if p.Render() != want.Render() {
		t.Errorf("profile renders %q, contract %q", p.Render(), want.Render())
	}
	prof.Spec.AcceleratorModes.MIG = []string{"sometimes"}
	if _, err := profileModePolicy(prof); err == nil {
		t.Error("a value outside the vocabulary was accepted")
	}
}
