package controller

import (
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// A host-health test that requests no accelerator, on a cluster whose default
// runtime shows such a pod no GPU, could only report the node's GPUs as not
// looked at (#1233). spec.runner.runtimeClassName is how a profile names the
// site's accelerator runtime instead: it must reach the pod verbatim, and a
// test that names none must get a pod with no RuntimeClass at all.
func TestRuntimeClassIsPassedThroughAndDefaultsToUnset(t *testing.T) {
	spec := burninv1alpha1.BurnInTestSpec{
		Kind:            burninv1alpha1.KindHostHealth,
		Scope:           burninv1alpha1.ScopeNode,
		DurationSeconds: 30,
	}
	pod, err := podForTest(newRun("r", "p", "node-a"), 0, 1, "t", &spec, nil, "node-a", nil,
		burninv1alpha1.TargetSelector{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.RuntimeClassName != nil {
		t.Errorf("RuntimeClassName = %q with none requested; an operator that "+
			"invented one would change the runtime of every existing profile", *pod.Spec.RuntimeClassName)
	}

	spec.Runner = &burninv1alpha1.RunnerSpec{}
	pod, err = podForTest(newRun("r", "p", "node-a"), 0, 1, "t", &spec, nil, "node-a", nil,
		burninv1alpha1.TargetSelector{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.RuntimeClassName != nil {
		t.Errorf("RuntimeClassName = %q from an empty runner block", *pod.Spec.RuntimeClassName)
	}

	spec.Runner = &burninv1alpha1.RunnerSpec{RuntimeClassName: "accel-runtime"}
	pod, err = podForTest(newRun("r", "p", "node-a"), 0, 1, "t", &spec, nil, "node-a", nil,
		burninv1alpha1.TargetSelector{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != "accel-runtime" {
		t.Errorf("RuntimeClassName = %v, want the requested class", pod.Spec.RuntimeClassName)
	}
	// No accelerator was requested, so none may be implied: the runner's
	// budget must still read "no allocation".
	if got := envOf(pod, "BURNIN_RESOURCE_LIMITS"); got != "" {
		t.Errorf("BURNIN_RESOURCE_LIMITS = %q for a test that requested nothing", got)
	}
}
