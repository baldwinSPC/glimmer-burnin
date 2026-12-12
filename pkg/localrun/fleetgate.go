package localrun

import (
	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// ApplyFleetGates is the bare-metal half of the operator's run-end fleet gate
// (#699, internal/controller/fleetgate.go), for results MERGED from several
// nodes' runs of one profile: one Run is one node, so a fleet verdict exists
// only once every node's results are together.
//
// results is modified in place. For each test carrying fleetGates, each
// Node-scope result that measured (Passed or Failed) is judged against its
// peers of the same hardware model through modelbaseline.JudgeFleet — the call
// the operator makes — and recorded the same way: an outlier or a missing
// value appends a Violation and moves Passed to Failed; a node that could not
// be judged gets a NotEvaluated entry. fingerprints maps node to fingerprint
// string and may be nil. A malformed gate is returned as an error and nothing
// is changed for that test.
func ApplyFleetGates(tests []PlannedTest, results []TestResult, fingerprints map[string]string) error {
	byNode := map[string][]map[string]string{}
	for _, r := range results {
		if len(r.Nodes) == 1 {
			byNode[r.Nodes[0]] = append(byNode[r.Nodes[0]], r.Metrics)
		}
	}
	for _, t := range tests {
		if len(t.Spec.FleetGates) == 0 {
			continue
		}
		var nodes []modelbaseline.FleetNode
		idx := map[string]int{}
		for i, r := range results {
			if r.Name != t.Name || len(r.Nodes) != 1 || (r.Phase != api.RunPassed && r.Phase != api.RunFailed) {
				continue
			}
			node := r.Nodes[0]
			group, err := modelbaseline.GroupOf(node, fingerprints[node], byNode[node]...)
			if err != nil {
				group = ""
			}
			idx[node] = i
			nodes = append(nodes, modelbaseline.FleetNode{Node: node, Group: group, Metrics: r.Metrics, Unmeasurable: r.Unmeasurable})
		}
		found, err := modelbaseline.JudgeFleet(t.Spec.FleetGates, nodes)
		if err != nil {
			return err
		}
		for node, fs := range found {
			r := &results[idx[node]]
			for _, f := range fs {
				v, ne := verdict.FleetRecord(f.Index, f.FleetFinding)
				if ne != nil {
					r.NotEvaluated = append(r.NotEvaluated, api.NotEvaluated{Metric: ne.Metric, Reason: ne.Reason})
				}
				if v == nil {
					continue
				}
				r.Violations = append(r.Violations, api.Violation{Index: v.Index, Metric: v.Metric, Cause: v.Cause, Kind: v.Kind, Reason: v.Reason})
				if r.Phase == api.RunPassed {
					r.Phase = api.RunFailed
					r.Message = v.Reason
				}
			}
		}
	}
	return nil
}
