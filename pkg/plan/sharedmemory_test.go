// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestRefuseInvalidSharedMemorySize(t *testing.T) {
	with := func(name, size string) Test {
		q := resource.MustParse(size)
		return Test{Name: name, Spec: api.BurnInTestSpec{Kind: api.KindNCCL,
			Runner: &api.RunnerSpec{SharedMemorySize: &q}}}
	}
	ok := []Test{
		{Name: "unset", Spec: api.BurnInTestSpec{Kind: api.KindNCCL, Runner: &api.RunnerSpec{}}},
		{Name: "no runner", Spec: api.BurnInTestSpec{Kind: api.KindNCCL}},
		with("sized", "2Gi"),
	}
	if err := RefuseInvalidSharedMemorySize(ok); err != nil {
		t.Fatalf("refused a sound plan: %v", err)
	}
	err := RefuseInvalidSharedMemorySize(append(ok, with("zero", "0"), with("negative", "-1Gi")))
	if err == nil {
		t.Fatal("a zero and a negative /dev/shm size were accepted")
	}
	for _, want := range []string{`"zero"`, `"negative"`, "sharedMemorySize"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func TestRefuseMemoryLimitBelowSharedMemory(t *testing.T) {
	mem := func(q string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(q)}}
	}
	shm := func(q string) *api.RunnerSpec {
		v := resource.MustParse(q)
		return &api.RunnerSpec{SharedMemorySize: &v}
	}
	nccl := func(name string, res corev1.ResourceRequirements, r *api.RunnerSpec) Test {
		return Test{Name: name, Spec: api.BurnInTestSpec{Kind: api.KindNCCL, Resources: res, Runner: r}}
	}
	ok := []Test{
		nccl("no limit", corev1.ResourceRequirements{}, nil),
		nccl("roomy", mem("9Gi"), nil),
		nccl("small shm, small limit", mem("3Gi"), shm("2Gi")),
		{Name: "not a shm kind", Spec: api.BurnInTestSpec{Kind: api.KindMemoryBW, Resources: mem("1Gi")}},
	}
	if err := RefuseMemoryLimitBelowSharedMemory(ok); err != nil {
		t.Fatalf("refused a sound plan: %v", err)
	}
	vendor := nccl("vendor", corev1.ResourceRequirements{}, &api.RunnerSpec{ImagesByVendor: []api.VendorImage{
		{Vendor: "nvidia", Image: "example.invalid/n:v1", Resources: func() *corev1.ResourceRequirements { r := mem("4Gi"); return &r }()}}})
	err := RefuseMemoryLimitBelowSharedMemory(append(ok,
		nccl("default", mem("6Gi"), nil),
		nccl("exact shm", mem("8Gi"), nil), // no headroom
		nccl("custom", mem("4Gi"), shm("4Gi")),
		vendor))
	if err == nil {
		t.Fatal("memory limits below sharedMemorySize plus headroom were accepted")
	}
	for _, want := range []string{`"default"`, `"exact shm"`, `"custom"`, `"vendor"`, "6Gi", "8Gi", "1Gi", "9Gi", "5Gi", "imagesByVendor[nvidia]", "sharedMemorySize"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), `"roomy"`) || strings.Contains(err.Error(), `"no limit"`) {
		t.Errorf("error %q names a sound test", err)
	}
}
