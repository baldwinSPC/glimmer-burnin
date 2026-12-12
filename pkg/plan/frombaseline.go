// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"errors"
	"fmt"
	"strings"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
)

// BaselineSource returns the library entry a fromBaseline threshold names,
// with the SHA-256 of the exact bytes it was read from. The operator reads a
// BurnInBaseline; `burnin run` reads a library directory.
type BaselineSource func(name string) (e *modelbaseline.Entry, contentDigest string, err error)

// ResolveFromBaseline turns every fromBaseline threshold in tests into a plain
// value, IN PLACE, before the plan is pinned (#699).
//
// RESOLVED ONCE, AT PLAN TIME, AND PINNED. The value is written into
// Threshold.Value and the baseline revision and digests into
// FromBaseline.Resolved, so everything downstream — the linter, the verdict,
// the envelope — reads an ordinary threshold, and a baseline edited or
// replaced mid-run cannot change a verdict already in flight. Both dispatchers
// call this, for the reason ExpandVariants is shared.
//
// Every problem across every test is reported, not the first: the caller is
// about to be told to fix a file. A spec that already carries Resolved is
// refused, because that record is the planner's to write and an author who
// writes it is claiming a provenance nothing checked.
func ResolveFromBaseline(tests []Test, src BaselineSource) error {
	type got struct {
		e      *modelbaseline.Entry
		digest string
		err    error
	}
	cache := map[string]got{}
	var bad []string
	for ti := range tests {
		t := &tests[ti]
		if !usesBaseline(t.Spec.Thresholds) {
			continue
		}
		// A fresh slice of fresh thresholds: the spec's slice and its
		// FromBaseline pointers may be shared with the profile the plan was
		// built from, and the plan is pinned precisely so it shares nothing.
		ths := make([]api.Threshold, len(t.Spec.Thresholds))
		for i := range t.Spec.Thresholds {
			ths[i] = *t.Spec.Thresholds[i].DeepCopy()
		}
		t.Spec.Thresholds = ths
		for i := range ths {
			th := &ths[i]
			rule := th.FromBaseline
			if rule == nil {
				continue
			}
			where := fmt.Sprintf("test %q threshold %d (%s)", t.Name, i, th.Metric)
			switch {
			case rule.Resolved != nil:
				bad = append(bad, where+": fromBaseline.resolved is written by the planner, not by an author")
				continue
			case th.Value != "":
				bad = append(bad, where+": set exactly one of value and fromBaseline")
				continue
			case src == nil:
				bad = append(bad, where+": "+modelbaseline.ErrNoBaselineLookup.Error())
				continue
			}
			g, ok := cache[rule.Baseline]
			if !ok {
				g.e, g.digest, g.err = src(rule.Baseline)
				if g.err == nil && g.e == nil {
					g.err = fmt.Errorf("baseline %q not found", rule.Baseline)
				}
				cache[rule.Baseline] = g
			}
			if g.err != nil {
				bad = append(bad, fmt.Sprintf("%s: baseline %q: %v", where, rule.Baseline, g.err))
				continue
			}
			key := rule.Key
			if key == "" {
				key = modelbaseline.MetricKey(t.Name, t.Axes, th.Metric)
			}
			res, err := modelbaseline.Resolve(g.e, key, th.Comparison, *rule)
			if err != nil {
				bad = append(bad, where+": "+err.Error())
				continue
			}
			th.Value = res.Value
			rule.Resolved = &api.ResolvedBaseline{
				Name: rule.Baseline, Key: g.e.Key, MetricKey: key, Revision: int32(g.e.Revision),
				ContentDigest: g.digest, InputDigest: g.e.InputDigest, N: int32(res.Dist.N),
			}
		}
	}
	if len(bad) > 0 {
		return errors.New("fromBaseline thresholds could not be resolved, so the run is refused before any node is touched: " + strings.Join(bad, "; "))
	}
	return nil
}

func usesBaseline(ths []api.Threshold) bool {
	for _, th := range ths {
		if th.FromBaseline != nil {
			return true
		}
	}
	return false
}
