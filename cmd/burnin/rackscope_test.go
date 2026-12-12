package main

import (
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// A Rack-scope test on bare metal is one tray with no rack verdict, and the
// user is told so rather than left believing the rack was judged.
func TestClusterOnlyFields_WarnsRackScopeHasNoRackVerdictHere(t *testing.T) {
	got := clusterOnlyFields("soak", api.BurnInTestSpec{Kind: api.KindComputeSmoke, Scope: api.ScopeRack}, nil)
	if len(got) != 1 || !strings.Contains(got[0], "no rack verdict") {
		t.Errorf("warnings = %q, want one saying no rack verdict is formed", got)
	}
}

// scaleUpDomain: Same is enforced only by the operator, and bare metal says so.
func TestClusterOnlyFields_WarnsSameScaleUpDomainIsNotCheckedHere(t *testing.T) {
	spec := api.BurnInTestSpec{Kind: api.KindNCCL, Scope: api.ScopeGroup, ScaleUpDomain: api.ScaleUpDomainSame}
	rank := int32(0)
	got := clusterOnlyFields("allreduce", spec, &localrun.Rendezvous{Rank: &rank})
	if len(got) != 1 || !strings.Contains(got[0], "scaleUpDomain: Same, which nothing here checks") {
		t.Errorf("warnings = %q, want one saying scaleUpDomain is not checked here", got)
	}
}
