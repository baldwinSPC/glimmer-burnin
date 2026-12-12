// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package group

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The rack alignment of a Group pulse run (#686) is a distance between ranks,
// so the fold derives it, and only from a full turnout of numbers.
func TestCombine_DerivesTheOnsetSpreadFromEveryRank(t *testing.T) {
	c := Combine(ranksOf(
		res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "0.400"}),
		res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "1.650"}),
		res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "0.900"}),
	))
	if got := c.Metrics["pulseOnsetSpreadMs"]; got != "1.25" {
		t.Errorf("pulseOnsetSpreadMs = %q, want 1.25 (1.650 - 0.400)", got)
	}
	if got := c.Metrics["pulseOnsetLagMs"]; got != "1.65" {
		t.Errorf("pulseOnsetLagMs = %q, want the latest rank's 1.65", got)
	}
}

func TestCombine_NoOnsetSpreadWithoutEveryRanksNumber(t *testing.T) {
	for _, c := range []struct {
		name  string
		ranks []Rank
	}{
		{"a rank did not report", ranksOf(
			res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "0.4"}),
			nil,
			res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "9"}),
		)},
		{"a rank reported no onset", ranksOf(
			res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "0.4"}),
			res(runner.VerdictPass, 0, map[string]string{"pulseSteps": "500"}),
		)},
		{"an onset is not a number", ranksOf(
			res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "0.4"}),
			res(runner.VerdictPass, 0, map[string]string{"pulseOnsetLagMs": "soon"}),
		)},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := Combine(c.ranks)
			if v, ok := got.Metrics["pulseOnsetSpreadMs"]; ok {
				t.Errorf("pulseOnsetSpreadMs = %q from a partial turnout; a spread over the ranks that answered "+
					"is tighter than the rack that ran", v)
			}
		})
	}
}
