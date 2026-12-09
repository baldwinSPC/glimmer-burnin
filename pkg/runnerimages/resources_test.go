// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runnerimages

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestVendorSelection(t *testing.T) {
	const amd = "ghcr.io/baldwinspc/glimmer-burnin-memory-bw-rocm:v0.1.0"
	nvidia, _ := Default(api.KindMemoryBW)
	hybrid := []string{"nvidia", "amd"}
	for _, tc := range []struct {
		name      string
		inventory []string
		limits    corev1.ResourceList
		wantImage string
		wantGPU   []string
		wantError string
	}{
		{"AMD with two devices", []string{"amd", "amd"}, nil, amd, nil, ""},
		{"NVIDIA fallback with no inventory", nil, nil, nvidia, nil, ""},
		{"AMD request without a fingerprint", nil, corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}, amd, []string{"amd"}, ""},
		{"AMD selected on hybrid", hybrid, corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}, amd, []string{"amd"}, ""},
		{"MIG selected on hybrid", []string{"amd", "nvidia"}, corev1.ResourceList{"nvidia.com/mig-1g.5gb": resource.MustParse("2")}, nvidia, []string{"nvidia"}, ""},
		{"ambiguous hybrid", hybrid, nil, "", nil, "multiple accelerator vendors"},
		{"wrong device request", []string{"amd"}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}, "", nil, "node reports amd"},
		{"zero count grants no access", []string{"amd"}, corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}, amd, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := api.BurnInTestSpec{Kind: api.KindMemoryBW, Resources: corev1.ResourceRequirements{Limits: tc.limits}}
			got, err := ResolveTest(&spec, tc.inventory)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || got.Image != tc.wantImage || !slices.Equal(got.GPUVendors, tc.wantGPU) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestPublishedAMDDefaults(t *testing.T) {
	for _, kind := range []api.TestKind{api.KindClockProbe, api.KindComputeSmoke, api.KindGPUBurn, api.KindThermalSoak, api.KindMemoryBW} {
		dir := string(kind) + "-rocm"
		want := "ghcr.io/baldwinspc/glimmer-burnin-" + dir + ":v0.1.0"
		got, err := Resolve(kind, nil, "amd")
		if err != nil || got != want || PublishedRunners()[dir] != want {
			t.Errorf("%s: image %q, %v, audited pin %q", kind, got, err, PublishedRunners()[dir])
		}
	}
	if _, err := Resolve(api.KindNCCL, nil, "amd"); err == nil {
		t.Fatal("RCCL requires a site-supplied image")
	}
}
