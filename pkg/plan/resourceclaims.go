// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// RefuseMalformedResourceClaims rejects a test whose spec.resourceClaims
// (#675, Dynamic Resource Allocation) could not do what it says, before any
// node is touched. The CRD's CEL rule covers the one-of on each entry; this
// repeats it for the paths that never pass through an apiserver (a pinned plan,
// the fake client) and adds what CEL cannot see across fields:
//
//   - Every pod claim must be named in spec.resources.claims (and in every
//     imagesByVendor resources override, which REPLACES spec.resources), and
//     every container claim must name a pod claim. A claim no container uses
//     still allocates the device to the pod, where nothing measures it, and
//     the runner's budget would count a device it cannot see.
//   - A named ResourceClaim (resourceClaimName) is ONE allocation on ONE node,
//     so it cannot serve the two or more nodes of a Pair or Group: every pod
//     after the first would wait for a claim bound elsewhere. (A Node-scope
//     test with more than one target is refused by the operator, which knows
//     the targets.)
//   - The operator-driven pods that are not built through the ordinary
//     launcher (a node-cycle test, and the probe and health tests a cycle
//     names) do not carry claims; a claim there would be silently dropped, so
//     it is refused instead.
//
// Shared by both dispatchers; `burnin run` additionally refuses any claim at
// all, because a bare host has no DRA driver to allocate one.
func RefuseMalformedResourceClaims(tests []Test) error {
	cycleNamed := map[string]string{}
	for _, t := range tests {
		if c := t.Spec.Cycle; c != nil && c.ProbeTest != "" {
			cycleNamed[c.ProbeTest] = "spec.cycle.probeTest of " + t.Name
		}
		if s := t.Spec.Soak; s != nil && s.ThermalCycle != nil && s.ThermalCycle.HealthTest != "" {
			cycleNamed[s.ThermalCycle.HealthTest] = "spec.soak.thermalCycle.healthTest of " + t.Name
		}
	}
	var bad []string
	for _, t := range tests {
		claims := t.Spec.ResourceClaims
		if len(claims) == 0 && !anyContainerClaim(t.Spec) {
			continue
		}
		pod := map[string]bool{}
		for _, c := range claims {
			switch {
			case strings.TrimSpace(c.Name) == "":
				bad = append(bad, fmt.Sprintf("test %q: a spec.resourceClaims entry has no name", t.Name))
			case pod[c.Name]:
				bad = append(bad, fmt.Sprintf("test %q: spec.resourceClaims names %q twice", t.Name, c.Name))
			case (c.ResourceClaimName == nil) == (c.ResourceClaimTemplateName == nil):
				bad = append(bad, fmt.Sprintf("test %q: spec.resourceClaims entry %q must set exactly one of resourceClaimName and resourceClaimTemplateName", t.Name, c.Name))
			case c.ResourceClaimName != nil && t.Spec.Scope != "" && t.Spec.Scope != api.ScopeNode:
				bad = append(bad, fmt.Sprintf("test %q: spec.resourceClaims entry %q names the ResourceClaim %q at scope %s; "+
					"one claim is allocated on one node and cannot serve every pod of a %s — use resourceClaimTemplateName",
					t.Name, c.Name, *c.ResourceClaimName, t.Spec.Scope, t.Spec.Scope))
			}
			pod[c.Name] = true
		}
		if t.Spec.Kind == api.KindNodeCycle {
			bad = append(bad, fmt.Sprintf("test %q is kind %s, whose pods the operator builds outside the ordinary launcher and which carry no resource claims", t.Name, api.KindNodeCycle))
		}
		if by, ok := cycleNamed[t.Name]; ok {
			bad = append(bad, fmt.Sprintf("test %q is the %s, whose pods carry no resource claims", t.Name, by))
		}
		for _, rr := range effectiveResources(t.Spec) {
			used := map[string]bool{}
			for _, cc := range rr.res.Claims {
				used[cc.Name] = true
				if !pod[cc.Name] {
					bad = append(bad, fmt.Sprintf("test %q: %s.claims names %q, which spec.resourceClaims does not list", t.Name, rr.where, cc.Name))
				}
			}
			for _, c := range claims {
				if c.Name != "" && !used[c.Name] {
					bad = append(bad, fmt.Sprintf("test %q: spec.resourceClaims lists %q but %s.claims does not name it, "+
						"so the device would be allocated to the pod and visible to no container", t.Name, c.Name, rr.where))
				}
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("%d problem(s) with spec.resourceClaims, so the run is refused before any node is touched: %s",
		len(bad), strings.Join(bad, "; "))
}

// HasResourceClaims reports whether a test asks for any DRA claim, on the pod
// or on its container.
func HasResourceClaims(spec api.BurnInTestSpec) bool {
	return len(spec.ResourceClaims) > 0 || anyContainerClaim(spec)
}

type placedResources struct {
	where string
	res   corev1.ResourceRequirements
}

// effectiveResources is every resource set the runner container may end up
// with: spec.resources, and each imagesByVendor override (which replaces it).
func effectiveResources(spec api.BurnInTestSpec) []placedResources {
	out := []placedResources{{where: "spec.resources", res: spec.Resources}}
	if spec.Runner != nil {
		for i, v := range spec.Runner.ImagesByVendor {
			if v.Resources != nil {
				out = append(out, placedResources{
					where: fmt.Sprintf("spec.runner.imagesByVendor[%d].resources", i),
					res:   *v.Resources,
				})
			}
		}
	}
	return out
}

func anyContainerClaim(spec api.BurnInTestSpec) bool {
	for _, rr := range effectiveResources(spec) {
		if len(rr.res.Claims) > 0 {
			return true
		}
	}
	return false
}
