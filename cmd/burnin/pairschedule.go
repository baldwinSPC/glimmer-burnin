// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"io"
	"strings"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

// splitNodes parses --nodes: comma-separated, blanks dropped.
func splitNodes(s string) []string {
	var out []string
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// printPairSchedules previews every pairSchedule test the way the operator
// would plan it: the same pkg/plan.SchedulePairs, so the waves printed here are
// the waves a cluster run executes over the same node list in the same order.
func printPairSchedules(w io.Writer, p localrun.Plan, nodes []string) {
	for _, t := range p.Tests {
		s := t.Spec.PairSchedule
		if s == nil {
			continue
		}
		_, _ = fmt.Fprintf(w, "\n%s: pairSchedule %s\n", t.Name, s.Pattern)
		switch {
		case s.Pattern == api.PairBipartite:
			_, _ = fmt.Fprintf(w, "  sides left=%v right=%v are chosen by node label in-cluster; not previewable here\n",
				s.Left, s.Right)
			continue
		case len(nodes) == 0:
			_, _ = fmt.Fprintf(w, "  pass --nodes a,b,c to preview its pairs and waves\n")
			continue
		}
		pairs, err := plan.SchedulePairs(*s, nodes, nil)
		if err != nil {
			_, _ = fmt.Fprintf(w, "  REFUSED: %v\n", err)
			continue
		}
		waves := 0
		for _, pr := range pairs {
			if pr.Wave > waves {
				waves = pr.Wave
			}
		}
		_, _ = fmt.Fprintf(w, "  %d pairs over %d nodes in %d waves (no node in two pairs of one wave; each pair holds 2 slots of maxConcurrentNodes)\n",
			len(pairs), len(nodes), waves)
		for wave := 1; wave <= waves; wave++ {
			var line []string
			for _, pr := range pairs {
				if pr.Wave == wave {
					l := pr.Server + "<->" + pr.Client
					if pr.Rail != "" {
						l = pr.Rail + ":" + l
					}
					line = append(line, l)
				}
			}
			_, _ = fmt.Fprintf(w, "  wave %d: %s\n", wave, strings.Join(line, "  "))
		}
	}
}
