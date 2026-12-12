// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runnerimages

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// These count-shaped resources have matching allocation checks in device_fold.h.
var resourceNames = map[string]string{"nvidia.com/gpu": VendorNVIDIA, "amd.com/gpu": "amd"}

// AMD's device plugin names partitioned parts by partition style under
// -resource_naming_strategy=mixed (amd.com/cpx_nps4) and by product under
// =product (amd.com/gpu-mi300x-cpx-nps4); each is a count of devices.
var resourcePrefixes = map[string]string{
	"nvidia.com/mig-": VendorNVIDIA,
	"amd.com/gpu-":    "amd",
	"amd.com/spx_":    "amd",
	"amd.com/dpx_":    "amd",
	"amd.com/tpx_":    "amd",
	"amd.com/qpx_":    "amd",
	"amd.com/cpx_":    "amd",
}

// ResourceNames and ResourcePrefixes describe the resources the dispatchers
// recognize as accelerator counts.
func ResourceNames() []string    { return slices.Sorted(maps.Keys(resourceNames)) }
func ResourcePrefixes() []string { return slices.Sorted(maps.Keys(resourcePrefixes)) }

func resourceVendor(name string) string {
	if vendor := resourceNames[name]; vendor != "" {
		return vendor
	}
	for prefix, vendor := range resourcePrefixes {
		if strings.HasPrefix(name, prefix) {
			return vendor
		}
	}
	return ""
}

// requestedVendors reads both limits and requests. Zero quantities grant no devices.
func requestedVendors(resources corev1.ResourceRequirements) ([]string, error) {
	found := map[string]bool{}
	for _, list := range []corev1.ResourceList{resources.Limits, resources.Requests} {
		for name, q := range list {
			v := resourceVendor(string(name))
			if v == "" || q.Sign() == 0 {
				continue
			}
			if q.Sign() < 0 {
				return nil, fmt.Errorf("negative accelerator quantity for %s", name)
			}
			found[v] = true
		}
	}
	return slices.Sorted(maps.Keys(found)), nil
}

// Selection binds the image to its resource requirements. The bare-metal
// dispatcher translates the GPU vendors in those requirements to device flags.
type Selection struct {
	Image      string
	Resources  corev1.ResourceRequirements
	GPUVendors []string
}

// ResolveTest selects the runner configuration for the reported inventory.
func ResolveTest(spec *api.BurnInTestSpec, observed []string) (Selection, error) {
	seen := map[string]bool{}
	for _, v := range observed {
		if v != "" && v != "unknown" {
			seen[v] = true
		}
	}
	known := slices.Sorted(maps.Keys(seen))
	vendor, err := selectVendor(spec, known)
	if err != nil {
		return Selection{}, err
	}
	resources, err := resourcesFor(spec, vendor)
	if err != nil {
		return Selection{}, err
	}
	requested, err := requestedVendors(resources)
	if err != nil {
		return Selection{}, err
	}
	for _, v := range requested {
		if len(known) > 0 && !seen[v] {
			return Selection{}, fmt.Errorf("test requests %s devices but the node reports %s", v, strings.Join(known, ", "))
		}
		if vendor != "" && vendor != v {
			return Selection{}, fmt.Errorf("runner for vendor %s requests %s devices", vendor, v)
		}
	}
	image, err := Resolve(spec.Kind, spec.Runner, vendor)
	if err != nil {
		return Selection{}, err
	}
	return Selection{Image: image, Resources: resources, GPUVendors: requested}, nil
}

func selectVendor(spec *api.BurnInTestSpec, known []string) (string, error) {
	if len(known) == 1 {
		return known[0], nil
	}
	requested, err := requestedVendors(spec.Resources)
	if err != nil {
		return "", err
	}
	if len(requested) == 1 {
		if len(known) > 0 && !slices.Contains(known, requested[0]) {
			return "", fmt.Errorf("test requests %s devices but the node reports %s", requested[0], strings.Join(known, ", "))
		}
		return requested[0], nil
	}
	if len(known) < 2 && len(requested) < 2 {
		return "", nil
	}
	// An explicit image can serve a custom multi-vendor workload. If it also
	// declares per-vendor resources, resourcesFor still requires a match.
	if spec.Runner != nil && spec.Runner.Image != "" {
		return "", nil
	}
	defaultVendor, _ := VendorOf(spec.Kind)
	if defaultVendor == VendorAny && (spec.Runner == nil || len(spec.Runner.ImagesByVendor) == 0) {
		return "", nil
	}
	return "", fmt.Errorf("multiple accelerator vendors: select one with a GPU resource in spec.resources")
}

// resourcesFor selects the requirements for the same node as the image.
func resourcesFor(spec *api.BurnInTestSpec, vendor string) (corev1.ResourceRequirements, error) {
	if spec.Runner != nil {
		requiresMatch := false
		for _, entry := range spec.Runner.ImagesByVendor {
			if entry.Vendor == vendor {
				if entry.Resources != nil {
					return *entry.Resources, nil
				}
				return spec.Resources, nil
			}
			requiresMatch = requiresMatch || entry.Resources != nil
		}
		if requiresMatch {
			return corev1.ResourceRequirements{}, fmt.Errorf("no resource selection for vendor %s: spec.runner.imagesByVendor must include this node's vendor", vendorOrUnknown(vendor))
		}
	}
	return spec.Resources, nil
}
