package main

import (
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// A Rack-scope test on bare metal is one tray with no rack verdict, and the
// user is told so rather than left believing the rack was judged.
func TestClusterOnlyFields_WarnsRackScopeHasNoRackVerdictHere(t *testing.T) {
	got := clusterOnlyFields("soak", api.BurnInTestSpec{Kind: api.KindComputeSmoke, Scope: api.ScopeRack}, nil)
	if len(got) != 1 || !strings.Contains(got[0], "no rack verdict") {
		t.Errorf("warnings = %q, want one saying no rack verdict is formed", got)
	}
}
