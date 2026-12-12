// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"strings"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

func matrixPlan(s api.PairSchedule) localrun.Plan {
	return localrun.Plan{Tests: []plan.Test{{
		Name: "ib", Spec: api.BurnInTestSpec{Scope: api.ScopePair, Kind: api.KindIBWriteBW, PairSchedule: &s},
	}}}
}

// `burnin plan --nodes` prints the waves a cluster would run, from the same
// scheduler the operator uses.
func TestPrintPairSchedules_PreviewsTheWaves(t *testing.T) {
	var out bytes.Buffer
	printPairSchedules(&out, matrixPlan(api.PairSchedule{Pattern: api.PairAllPairs}), splitNodes("a, b,c,d,"))
	got := out.String()
	for _, want := range []string{"ib: pairSchedule AllPairs", "6 pairs over 4 nodes in 3 waves", "wave 1:", "wave 3:"} {
		if !strings.Contains(got, want) {
			t.Errorf("preview lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "wave 4:") {
		t.Errorf("four nodes all-pairs needs 3 waves, preview shows more:\n%s", got)
	}

	out.Reset()
	printPairSchedules(&out, matrixPlan(api.PairSchedule{Pattern: api.PairRailByRail, Rails: []string{"r0", "r1"}}), splitNodes("a,b,c"))
	if got := out.String(); !strings.Contains(got, "6 pairs over 3 nodes in 6 waves") || !strings.Contains(got, "r1:a<->") {
		t.Errorf("rail-by-rail preview:\n%s", got)
	}

	out.Reset()
	printPairSchedules(&out, matrixPlan(api.PairSchedule{Pattern: api.PairRing}), nil)
	if !strings.Contains(out.String(), "pass --nodes") {
		t.Errorf("without --nodes the preview must say how to get one:\n%s", out.String())
	}

	out.Reset()
	printPairSchedules(&out, matrixPlan(api.PairSchedule{Pattern: api.PairBipartite,
		Left: map[string]string{"r": "1"}, Right: map[string]string{"r": "2"}}), splitNodes("a,b"))
	if !strings.Contains(out.String(), "not previewable") {
		t.Errorf("bipartite sides cannot be resolved without node labels, and the preview must say so:\n%s", out.String())
	}
}

// One machine cannot run a matrix; saying nothing would leave the author
// believing N(N-1)/2 links were measured.
func TestClusterOnlyFields_WarnsThatAPairScheduleRunsAsOneLinkHere(t *testing.T) {
	s := api.PairSchedule{Pattern: api.PairAllPairs}
	warnings := clusterOnlyFields("ib", api.BurnInTestSpec{Scope: api.ScopePair, PairSchedule: &s}, &localrun.Rendezvous{Role: localrun.RoleServer})
	if len(warnings) != 1 || !strings.Contains(warnings[0], "ONE link") {
		t.Fatalf("warnings = %v", warnings)
	}
}
