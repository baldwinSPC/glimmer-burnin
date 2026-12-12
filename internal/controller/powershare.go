package controller

import (
	"context"
	"strconv"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// PER-TEST POWER SHARES.
//
// Every power gate — the rack budget, the BurnInPolicy facility budget and the
// BurnInFacilityCeiling — counts a loaded node at its declared full-load draw.
// A test may declare spec.powerPercent, its share of that draw while it runs.
// A run's share is the largest share any one step puts on a node: a test on
// its own counts its share, and a mixed-load stage counts the sum of its
// members' shares, capped at 100, because they run together. A test with no
// powerPercent counts 100, so one unset member makes its stage, and so the
// run, count the whole draw, exactly as before the field existed.
//
// The share only ever scales a draw the gate already knows. A node whose draw
// is unknown is refused or held as it always was: a percentage of an unknown
// is still unknown.
//
// The share is a property of the run, fixed at plan time, so every node the
// run holds counts at it for the whole run. It is stamped on each node the run
// cordons (AnnotationLoadPercent) so that other runs' gates can read it without
// decoding this run's plan; a run that has not pinned a plan, or a node with no
// stamp, counts at 100.

// fullShare is a whole node's full-load draw, in percent.
const fullShare = 100

// powerPercent is the most of a node's full-load draw the tests put on it at
// once. Stage members are summed by stage name, whether or not they are
// adjacent: planStages refuses non-adjacent members anyway, and counting them
// together can only count more.
func powerPercent(tests []plannedTest) int {
	share := func(t plannedTest) int {
		if p := t.Spec.PowerPercent; p != nil && *p > 0 && *p <= fullShare {
			return int(*p)
		}
		return fullShare
	}
	most := 0
	stages := map[string]int{}
	for _, t := range tests {
		s := share(t)
		if t.Stage != "" {
			stages[t.Stage] += s
			s = stages[t.Stage]
		}
		if s > fullShare {
			s = fullShare
		}
		if s > most {
			most = s
		}
	}
	if most == 0 {
		return fullShare
	}
	return most
}

// runPowerPercent is the share a run's pinned plan puts on each node it holds;
// fullShare when it has no plan that decodes.
func runPowerPercent(ctx context.Context, run *burninv1alpha1.BurnInRun) int {
	p := pinnedPlanFor(ctx, run)
	if p == nil {
		return fullShare
	}
	return powerPercent(p.Tests)
}

// loadPercentOf is the share a held node's stamp declares; fullShare when it
// carries none, or one that is not a whole number from 1 to 100.
func loadPercentOf(node *corev1.Node) int {
	if node == nil {
		return fullShare
	}
	raw, ok := node.Annotations[burninv1alpha1.AnnotationLoadPercentKey()]
	if !ok {
		return fullShare
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 || v > fullShare {
		return fullShare
	}
	return v
}

// scaledWatts is share percent of w, rounded up so a share never counts less
// than it declares. A share outside 1..99 counts the whole draw.
func scaledWatts(w int64, share int) int64 {
	if share <= 0 || share >= fullShare || w <= 0 {
		return w
	}
	return (w*int64(share) + fullShare - 1) / fullShare
}

// stampLoadPercent records share on a node this run is claiming, or removes a
// stale stamp when the run counts the whole draw.
func stampLoadPercent(node *corev1.Node, share int) {
	if share >= fullShare {
		delete(node.Annotations, burninv1alpha1.AnnotationLoadPercentKey())
		return
	}
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[burninv1alpha1.AnnotationLoadPercentKey()] = strconv.Itoa(share)
}
