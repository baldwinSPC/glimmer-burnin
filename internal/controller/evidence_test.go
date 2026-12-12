package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// assertNoEvidence asserts the #611 outcome: no failure was invented, but the
// run is not Passed either — it is Error with EvidenceSufficient False, naming
// exactly the given nodes.
func assertNoEvidence(t *testing.T, run *burninv1alpha1.BurnInRun, nodes ...string) {
	t.Helper()
	if run.Status.Phase == burninv1alpha1.RunFailed {
		t.Fatalf("run phase = Failed — a skip is never a hardware verdict")
	}
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("run phase = %q, want Error — nothing required was measured on %v, so the run must not pass", run.Status.Phase, nodes)
	}
	c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionEvidenceSufficient)
	if c == nil {
		t.Fatalf("no %s condition; the cause of the Error is not machine-readable", burninv1alpha1.ConditionEvidenceSufficient)
	}
	if c.Status != "False" || c.Reason != burninv1alpha1.ReasonNoEvidence {
		t.Errorf("condition = %s/%s, want False/%s", c.Status, c.Reason, burninv1alpha1.ReasonNoEvidence)
	}
	for _, n := range nodes {
		if !strings.Contains(c.Message, n) {
			t.Errorf("condition message does not name %s: %q", n, c.Message)
		}
	}
}

// assertEvidenceNotFlagged asserts a run that had its evidence carries no
// EvidenceSufficient condition at all.
func assertEvidenceNotFlagged(t *testing.T, run *burninv1alpha1.BurnInRun) {
	t.Helper()
	if c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionEvidenceSufficient); c != nil {
		t.Errorf("unexpected %s condition on a run with evidence: %+v", c.Type, c)
	}
}

// driveRun finishes every live pod with whatever out says for its (test,
// node), reconciling between, until the run settles.
func driveRun(t *testing.T, h *harness, out func(test, node string) (int, string)) *burninv1alpha1.BurnInRun {
	t.Helper()
	for i := 0; i < 50; i++ {
		h.reconcile("run1")
		if isTerminal(h.run("run1").Status.Phase) {
			return h.run("run1")
		}
		for _, pod := range h.livePods("run1") {
			code, stdout := out(pod.Labels[labelTest()], pod.Labels[labelNode()])
			reason := "Completed"
			if code != 0 {
				reason = "Error"
			}
			h.finishPod(pod, code, stdout, reason)
		}
	}
	t.Fatalf("run did not settle: %+v", h.run("run1").Status)
	return nil
}

// One required test passed alongside one that skipped: the skip is the
// runner's honest "does not apply", the pass is the evidence, and the run is
// Passed.
func TestEvidence_OnePassOneSkipPasses(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		smokeTest("fp8"),
		profile("acceptance", nil, false, testRef("fp4"), testRef("fp8")),
		newRun("run1", "acceptance", "spark-a"),
	)
	run := driveRun(t, h, func(test, _ string) (int, string) {
		if test == "fp8" {
			return 2, "WMMA_GEMM_SKIP: not supported\n"
		}
		return 0, fp4Stdout
	})
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("run phase = %q, want Passed: %+v", run.Status.Phase, run.Status.Results)
	}
	assertEvidenceNotFlagged(t, run)
}

// Every required test skipped on every node: Error, NoEvidence.
func TestEvidence_AllRequiredSkippedIsNoEvidence(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		smokeTest("fp8"),
		profile("acceptance", nil, false, testRef("fp4"), testRef("fp8")),
		newRun("run1", "acceptance", "spark-a"),
	)
	run := driveRun(t, h, func(string, string) (int, string) { return 2, "FP4_GEMM_SKIP\n" })
	if run.Status.Skipped != 2 || run.Status.Errored != 0 {
		t.Errorf("skipped=%d errored=%d; the results themselves must stay Skipped", run.Status.Skipped, run.Status.Errored)
	}
	assertNoEvidence(t, run, "spark-a")
}

// The rule is per NODE. spark-a measured clean; spark-b skipped everything. One
// node's pass does not vouch for the other.
func TestEvidence_PerNode(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"), gb10Node("spark-b"),
		smokeTest("fp4"),
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a", "spark-b"),
	)
	run := driveRun(t, h, func(_, node string) (int, string) {
		if node == "spark-b" {
			return 2, "FP4_GEMM_SKIP\n"
		}
		return 0, fp4Stdout
	})
	assertNoEvidence(t, run, "spark-b")
	c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionEvidenceSufficient)
	if strings.Contains(c.Message, "spark-a") {
		t.Errorf("spark-a had its evidence and must not be named: %q", c.Message)
	}
}

// An optional test that passes does not stand in for a required one.
func TestEvidence_OptionalPassDoesNotRescueRequiredSkip(t *testing.T) {
	notRequired := false
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		smokeTest("extra"),
		profile("acceptance", nil, false,
			testRef("fp4"),
			burninv1alpha1.ProfileTest{TestRef: "extra", Required: &notRequired}),
		newRun("run1", "acceptance", "spark-a"),
	)
	run := driveRun(t, h, func(test, _ string) (int, string) {
		if test == "fp4" {
			return 2, "FP4_GEMM_SKIP\n"
		}
		return 0, fp4Stdout
	})
	assertNoEvidence(t, run, "spark-a")
}

// An optional test that skips does not hurt a node with its required pass.
func TestEvidence_OptionalSkipDoesNotFailTheRun(t *testing.T) {
	notRequired := false
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		smokeTest("extra"),
		profile("acceptance", nil, false,
			testRef("fp4"),
			burninv1alpha1.ProfileTest{TestRef: "extra", Required: &notRequired}),
		newRun("run1", "acceptance", "spark-a"),
	)
	run := driveRun(t, h, func(test, _ string) (int, string) {
		if test == "extra" {
			return 2, "EXTRA_SKIP\n"
		}
		return 0, fp4Stdout
	})
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("run phase = %q, want Passed", run.Status.Phase)
	}
	assertEvidenceNotFlagged(t, run)
}

// spec.minimumEvidence raises the floor; one pass is then not enough.
func TestEvidence_MinimumEvidenceRaisesTheFloor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fp8      func() (int, string)
		wantPass bool
	}{
		{"two passes clear two", func() (int, string) { return 0, fp4Stdout }, true},
		{"one pass does not clear two", func() (int, string) { return 2, "WMMA_GEMM_SKIP\n" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			two := int32(2)
			prof := profile("acceptance", nil, false, testRef("fp4"), testRef("fp8"))
			prof.Spec.MinimumEvidence = &two
			h := newHarness(t,
				gb10Node("spark-a"),
				smokeTest("fp4"),
				smokeTest("fp8"),
				prof,
				newRun("run1", "acceptance", "spark-a"),
			)
			run := driveRun(t, h, func(test, _ string) (int, string) {
				if test == "fp8" {
					return tc.fp8()
				}
				return 0, fp4Stdout
			})
			if tc.wantPass {
				if run.Status.Phase != burninv1alpha1.RunPassed {
					t.Fatalf("run phase = %q, want Passed", run.Status.Phase)
				}
				return
			}
			assertNoEvidence(t, run, "spark-a")
		})
	}
}

// A required failure still wins: the evidence rule only ever turns a would-be
// Passed into Error, never a Failed into anything.
func TestEvidence_RequiredFailureStillFails(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		smokeTest("fp8"),
		profile("acceptance", nil, false, testRef("fp4"), testRef("fp8")),
		newRun("run1", "acceptance", "spark-a"),
	)
	run := driveRun(t, h, func(test, _ string) (int, string) {
		if test == "fp8" {
			return 1, "FP8_GEMM_FAIL\n"
		}
		return 2, "FP4_GEMM_SKIP\n"
	})
	if run.Status.Phase != burninv1alpha1.RunFailed {
		t.Fatalf("run phase = %q, want Failed", run.Status.Phase)
	}
	assertEvidenceNotFlagged(t, run)
}

// ─── #618: a thresholdless test that printed nothing ──────────────────────────

func customTest(name string, requireOutput bool) *burninv1alpha1.BurnInTest {
	t := smokeTest(name)
	t.Spec.Kind = burninv1alpha1.KindCustom
	t.Spec.Runner = &burninv1alpha1.RunnerSpec{Image: "example.invalid/custom:v1"}
	t.Spec.RequireOutput = requireOutput
	return t
}

func TestSilentPass(t *testing.T) {
	for _, tc := range []struct {
		name   string
		test   *burninv1alpha1.BurnInTest
		stdout string
		want   burninv1alpha1.RunPhase
	}{
		{"built-in, pass marker and no metric", smokeTest("t"), "FP4_GEMM_PASS\n", burninv1alpha1.RunPassed},
		{"built-in, a non-marker line only", smokeTest("t"), "done\n", burninv1alpha1.RunError},
		{"custom, nothing printed, keeps exit-0-is-the-gate", customTest("t", false), "", burninv1alpha1.RunPassed},
		{"custom with requireOutput, nothing printed", customTest("t", true), "", burninv1alpha1.RunError},
		{"custom with requireOutput, a metric", customTest("t", true), "widgets=3\n", burninv1alpha1.RunPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"),
				tc.test,
				profile("acceptance", nil, false, testRef("t")),
				newRun("run1", "acceptance", "spark-a"),
			)
			run := driveRun(t, h, func(string, string) (int, string) { return 0, tc.stdout })
			res := run.Status.Results[0]
			if res.Phase != tc.want {
				t.Fatalf("result = %q, want %q: %q", res.Phase, tc.want, res.Message)
			}
			if tc.want == burninv1alpha1.RunError && !strings.HasPrefix(res.Message, runner.SilentPassMessage) {
				t.Errorf("message = %q, want the silent-pass explanation", res.Message)
			}
		})
	}
}

// A profile with no required test at all certifies nothing, however its
// optional tests went.
func TestEvidence_AllOptionalProfileIsNoEvidence(t *testing.T) {
	notRequired := false
	h := newHarness(t,
		gb10Node("spark-a"),
		smokeTest("fp4"),
		profile("acceptance", nil, false,
			burninv1alpha1.ProfileTest{TestRef: "fp4", Required: &notRequired}),
		newRun("run1", "acceptance", "spark-a"),
	)
	run := driveRun(t, h, func(string, string) (int, string) { return 0, fp4Stdout })
	assertNoEvidence(t, run, "spark-a")
}
