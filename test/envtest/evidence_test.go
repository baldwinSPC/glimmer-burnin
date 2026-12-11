package envtest

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The evidence rule (#611) against a real apiserver: the verdict and the
// EvidenceSufficient condition explaining it must survive the status
// subresource write that terminate() makes, or a run reads as an unexplained
// Error to everything outside the manager.

const skipped = "CUSTOM_SKIP: not applicable here\n"

func evidenceCondition(run *burninv1alpha1.BurnInRun) string {
	c := meta.FindStatusCondition(run.Status.Conditions, burninv1alpha1.ConditionEvidenceSufficient)
	if c == nil {
		return ""
	}
	return string(c.Status) + "/" + c.Reason + ": " + c.Message
}

func TestEvidence_AllSkippedIsNoEvidence(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "all-skip")
	newNode(t, node)
	create(t,
		customTest(ns, "a", nil),
		customTest(ns, "b", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "a"}, burninv1alpha1.ProfileTest{TestRef: "b"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.script("", script{stdout: skipped, exitCode: 2})
	d.reconcilerOver(admin)

	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error — every required test skipped: %s", run.Status.Phase, summarise(run))
	}
	if run.Status.Skipped != 2 {
		t.Errorf("skipped = %d, want 2: %s", run.Status.Skipped, summarise(run))
	}
	got := evidenceCondition(run)
	if !strings.HasPrefix(got, "False/"+burninv1alpha1.ReasonNoEvidence) || !strings.Contains(got, node) {
		t.Errorf("condition = %q, want False/%s naming %s", got, burninv1alpha1.ReasonNoEvidence, node)
	}
}

func TestEvidence_OnePassedIsEnough(t *testing.T) {
	ns := newNamespace(t)
	node := nodeName(t, "one-pass")
	newNode(t, node)
	create(t,
		customTest(ns, "a", nil),
		customTest(ns, "b", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "a"}, burninv1alpha1.ProfileTest{TestRef: "b"}),
		runFor(ns, "run", "acceptance", []string{node}, nil),
	)
	d := newDriver(t, ns)
	d.script("a", script{stdout: "miscompares=0\n"})
	d.script("b", script{stdout: skipped, exitCode: 2})
	d.reconcilerOver(admin)

	run := d.run("run", 40)
	if run.Status.Phase != burninv1alpha1.RunPassed {
		t.Fatalf("phase = %q, want Passed: %s", run.Status.Phase, summarise(run))
	}
	if got := evidenceCondition(run); got != "" {
		t.Errorf("a run with its evidence carries %q", got)
	}
}

func TestEvidence_PerNode(t *testing.T) {
	ns := newNamespace(t)
	a, b := nodeName(t, "ev-a"), nodeName(t, "ev-b")
	newNode(t, a)
	newNode(t, b)
	create(t,
		customTest(ns, "smoke", nil),
		profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "smoke"}),
		runFor(ns, "run", "acceptance", []string{a, b}, nil),
	)
	d := newDriver(t, ns)
	d.script("smoke", script{stdout: "miscompares=0\n"})
	d.script("smoke@"+b, script{stdout: skipped, exitCode: 2})
	d.reconcilerOver(admin)

	run := d.run("run", 60)
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error — %s measured nothing: %s", run.Status.Phase, b, summarise(run))
	}
	got := evidenceCondition(run)
	if !strings.Contains(got, b) || strings.Contains(got, a) {
		t.Errorf("condition = %q, want it to name %s and not %s", got, b, a)
	}
}
