// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func claimTest(name string, scope api.TestScope, claims []corev1.PodResourceClaim, used ...string) Test {
	spec := api.BurnInTestSpec{Kind: api.KindGPUBurn, Scope: scope, ResourceClaims: claims}
	for _, u := range used {
		spec.Resources.Claims = append(spec.Resources.Claims, corev1.ResourceClaim{Name: u})
	}
	return Test{Name: name, Spec: spec}
}

func TestRefuseMalformedResourceClaims(t *testing.T) {
	tmpl := func(n string) corev1.PodResourceClaim {
		return corev1.PodResourceClaim{Name: n, ResourceClaimTemplateName: ptr("t-" + n)}
	}
	named := corev1.PodResourceClaim{Name: "g", ResourceClaimName: ptr("shared")}
	for _, tc := range []struct {
		name  string
		tests []Test
		want  string // "" = accepted
	}{
		{"no claims", []Test{claimTest("a", api.ScopeNode, nil)}, ""},
		{"used template", []Test{claimTest("a", api.ScopeGroup, []corev1.PodResourceClaim{tmpl("g"), tmpl("imex")}, "g", "imex")}, ""},
		{"named claim at Node scope", []Test{claimTest("a", api.ScopeNode, []corev1.PodResourceClaim{named}, "g")}, ""},
		{"named claim at Group scope", []Test{claimTest("a", api.ScopeGroup, []corev1.PodResourceClaim{named}, "g")}, "cannot serve every pod"},
		{"named claim at Pair scope", []Test{claimTest("a", api.ScopePair, []corev1.PodResourceClaim{named}, "g")}, "cannot serve every pod"},
		{"claim no container uses", []Test{claimTest("a", api.ScopeNode, []corev1.PodResourceClaim{tmpl("g")})}, "visible to no container"},
		{"container claim with no pod claim", []Test{claimTest("a", api.ScopeNode, nil, "g")}, "does not list"},
		{"both names", []Test{claimTest("a", api.ScopeNode, []corev1.PodResourceClaim{{Name: "g", ResourceClaimName: ptr("x"), ResourceClaimTemplateName: ptr("y")}}, "g")}, "exactly one"},
		{"neither name", []Test{claimTest("a", api.ScopeNode, []corev1.PodResourceClaim{{Name: "g"}}, "g")}, "exactly one"},
		{"duplicate", []Test{claimTest("a", api.ScopeNode, []corev1.PodResourceClaim{tmpl("g"), tmpl("g")}, "g")}, "twice"},
		{"node-cycle", []Test{func() Test {
			t := claimTest("a", api.ScopeNode, []corev1.PodResourceClaim{tmpl("g")}, "g")
			t.Spec.Kind = api.KindNodeCycle
			return t
		}()}, "carry no resource claims"},
		{"a cycle's probe", []Test{
			{Name: "cycle", Spec: api.BurnInTestSpec{Kind: api.KindNodeCycle, Cycle: &api.CycleSpec{ProbeTest: "probe"}}},
			claimTest("probe", api.ScopeNode, []corev1.PodResourceClaim{tmpl("g")}, "g"),
		}, "carry no resource claims"},
		{"an imagesByVendor override that drops the claim", []Test{func() Test {
			t := claimTest("a", api.ScopeNode, []corev1.PodResourceClaim{tmpl("g")}, "g")
			t.Spec.Runner = &api.RunnerSpec{ImagesByVendor: []api.VendorImage{{Vendor: "nvidia", Image: "x", Resources: &corev1.ResourceRequirements{}}}}
			return t
		}()}, "imagesByVendor[0].resources"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := RefuseMalformedResourceClaims(tc.tests)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestHasResourceClaims(t *testing.T) {
	if HasResourceClaims(api.BurnInTestSpec{}) {
		t.Error("an empty spec has claims")
	}
	if !HasResourceClaims(api.BurnInTestSpec{Resources: corev1.ResourceRequirements{Claims: []corev1.ResourceClaim{{Name: "g"}}}}) {
		t.Error("a container claim alone is not seen")
	}
}
