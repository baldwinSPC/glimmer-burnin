package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestCPUBenchGetsADefaultCPURequestAndNoLimit(t *testing.T) {
	got := kindDefaultResources(burninv1alpha1.KindCPUBench, corev1.ResourceRequirements{})
	if q := got.Requests[corev1.ResourceCPU]; q.Cmp(resource.MustParse("1")) != 0 {
		t.Errorf("cpu request = %v, want 1", q.String())
	}
	if _, ok := got.Limits[corev1.ResourceCPU]; ok {
		t.Error("a default CPU limit would throttle the pinned threads and read as a slow core")
	}
}

func TestCPUBenchDefaultNeverOverridesOrMutatesTheTest(t *testing.T) {
	in := corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}}
	if got := kindDefaultResources(burninv1alpha1.KindCPUBench, in); len(got.Requests) != 0 || got.Limits.Cpu().Cmp(resource.MustParse("8")) != 0 {
		t.Errorf("a test that set a CPU limit was changed: %+v", got)
	}
	in = corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("32")}}
	if got := kindDefaultResources(burninv1alpha1.KindCPUBench, in); got.Requests.Cpu().Cmp(resource.MustParse("32")) != 0 {
		t.Errorf("an explicit request was overridden: %+v", got)
	}
	// Other resources are carried over and the caller's map is not written to.
	in = corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}}
	got := kindDefaultResources(burninv1alpha1.KindCPUBench, in)
	if got.Requests.Memory().IsZero() || got.Requests.Cpu().IsZero() {
		t.Errorf("want memory kept and cpu added: %+v", got)
	}
	if _, ok := in.Requests[corev1.ResourceCPU]; ok {
		t.Error("the spec's own resource map was mutated")
	}
}

func TestOtherKindsKeepTheirResourcesUntouched(t *testing.T) {
	if got := kindDefaultResources(burninv1alpha1.KindMemoryStress, corev1.ResourceRequirements{}); len(got.Requests) != 0 {
		t.Errorf("memory-stress got defaults: %+v", got)
	}
}
