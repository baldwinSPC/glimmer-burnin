package envtest

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// spec.runner.runtimeClassName (#1233) must survive the apiserver: a CRD that
// did not carry it would PRUNE it silently, and the pod would run under the
// default runtime the field exists to avoid, reporting the node's GPUs as not
// looked at with nothing saying why. It must also be shaped like the object
// name it is, so a typo is refused at apply rather than at pod creation.
func TestRunnerRuntimeClassNameIsKeptAndShaped(t *testing.T) {
	runtimeClass := func(v string) func(ns, name string) *unstructured.Unstructured {
		return func(ns, name string) *unstructured.Unstructured {
			return rawTest(ns, name, map[string]any{"runner": map[string]any{"runtimeClassName": v}})
		}
	}
	runCELCases(t, []celCase{
		{name: "a RuntimeClass name", obj: runtimeClass("accel-runtime")},
		{name: "a dotted RuntimeClass name", obj: runtimeClass("accel.example.com")},
		{name: "upper case", obj: runtimeClass("Accel"), want: "runtimeClassName"},
		{name: "an underscore", obj: runtimeClass("accel_runtime"), want: "runtimeClassName"},
	})

	ns := newNamespace(t)
	ctx := context.Background()
	if err := admin.Create(ctx, rawTest(ns, "kept", map[string]any{
		"runner": map[string]any{"runtimeClassName": "accel-runtime"},
	})); err != nil {
		t.Fatal(err)
	}
	var got burninv1alpha1.BurnInTest
	if err := admin.Get(ctx, types.NamespacedName{Namespace: ns, Name: "kept"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Runner == nil || got.Spec.Runner.RuntimeClassName != "accel-runtime" {
		t.Errorf("runtimeClassName did not survive the apiserver: runner = %+v", got.Spec.Runner)
	}
}
