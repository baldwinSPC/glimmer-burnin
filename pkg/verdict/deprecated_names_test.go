// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package verdict

import (
	"fmt"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// #685: the fabric link metrics are canonical under fabricLink* names and the
// ib* names they replaced are deprecated aliases. A threshold on the old name
// and the same threshold on the new name must judge identically on every shape
// of result a node can produce: the current probe on an InfiniBand node (both
// names), the current probe on an Ethernet fabric (neutral only), a runner image
// published before the rename (ib* only), an unmeasurable declaration under
// either name, and nothing at all.
func TestDeprecatedAndNeutralLinkNamesJudgeIdentically(t *testing.T) {
	aliases := contract.MetricAliases()
	pairs := 0
	for old, neutral := range aliases {
		if _, deprecated := contract.DeprecatedMetricReplacement(old); !deprecated {
			continue
		}
		pairs++
		for _, value := range []string{"0", "1", "400"} {
			shapes := []struct {
				name         string
				metrics      map[string]string
				unmeasurable map[string]bool
			}{
				{"both names", map[string]string{old: value, neutral: value}, nil},
				{"neutral only", map[string]string{neutral: value}, nil},
				{"deprecated only", map[string]string{old: value}, nil},
				{"neutral unmeasurable", map[string]string{}, map[string]bool{neutral: true}},
				{"deprecated unmeasurable", map[string]string{}, map[string]bool{old: true}},
				{"nothing", map[string]string{}, nil},
			}
			for _, sh := range shapes {
				for _, gate := range []struct {
					cmp contract.Comparison
					val string
				}{{contract.EQ, "0"}, {contract.GTE, "400"}, {contract.LTE, "0"}} {
					for _, app := range []contract.Applicability{contract.Required, contract.RequiredIfMeasurable} {
						mk := func(name string) []contract.Threshold {
							return []contract.Threshold{{Metric: name, Comparison: gate.cmp, Value: gate.val, Applicability: app}}
						}
						o := Evaluate(sh.metrics, sh.unmeasurable, mk(old))
						n := Evaluate(sh.metrics, sh.unmeasurable, mk(neutral))
						if judgement(o) != judgement(n) {
							t.Errorf("%s vs %s, %s=%s, %s %s %s: old judged %s, new judged %s",
								old, neutral, sh.name, value, gate.cmp, gate.val, app, judgement(o), judgement(n))
						}
					}
				}
			}
		}
	}
	if pairs == 0 {
		t.Fatal("no deprecated metric names; this test checked nothing")
	}
}

// One concrete case written out, so the property above is not only
// self-consistent: an inactive port fails a gate on either spelling, and a
// clean node passes it, whichever name the node reported.
func TestDeprecatedLinkNameGatesTheSameValue(t *testing.T) {
	for _, metrics := range []map[string]string{
		{"ibPortsNotActive": "1", "fabricLinkPortsNotActive": "1"},
		{"fabricLinkPortsNotActive": "1"},
		{"ibPortsNotActive": "1"},
	} {
		for _, name := range []string{"ibPortsNotActive", "fabricLinkPortsNotActive"} {
			out := Evaluate(metrics, nil, []contract.Threshold{{Metric: name, Comparison: contract.EQ, Value: "0"}})
			if out.Passed || len(out.Violations) != 1 || out.Violations[0].Kind != KindUnsatisfied || out.Violations[0].Metric != name {
				t.Errorf("%s Equal 0 on %v = %+v; want one unsatisfied violation naming %s", name, metrics, out, name)
			}
		}
	}
	for _, name := range []string{"ibPortsNotActive", "fabricLinkPortsNotActive"} {
		if out := Evaluate(map[string]string{"fabricLinkPortsNotActive": "0"}, nil,
			[]contract.Threshold{{Metric: name, Comparison: contract.EQ, Value: "0"}}); !out.Passed {
			t.Errorf("%s Equal 0 on a clean Ethernet-fabric node = %+v; want pass", name, out.Violations)
		}
	}
}

func judgement(o Outcome) string {
	s := fmt.Sprintf("passed=%v", o.Passed)
	for _, v := range o.Violations {
		s += fmt.Sprintf(" violation=%s", v.Kind)
	}
	for _, ne := range o.NotEvaluated {
		s += fmt.Sprintf(" notEvaluated=%s", ne.Reason)
	}
	return s
}
