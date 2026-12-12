package modelbaseline

import (
	"errors"
	"fmt"
	"sort"

	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// FleetNode is one node's result of ONE test in ONE run, as a dispatcher holds
// it. Both dispatchers build these from their own result types and call
// JudgeFleet, so a fleet gate decides the same way in-cluster and on bare metal.
type FleetNode struct {
	Node string
	// Group is the node's peer group, normally GroupOf's answer. Empty means no
	// model is known, and the node is not judged: there is no way to choose
	// its peers.
	Group        string
	Metrics      map[string]string
	Unmeasurable []string
}

// GroupOf is a node's peer group: its Signature key from every result the node
// reported in the run, so a node is grouped by what it IS and not by which test
// happened to print gpuName. Empty when no GPU model is known.
func GroupOf(node, fingerprint string, metrics ...map[string]string) (string, error) {
	s, err := NodeEvidence(node, fingerprint, metrics...)
	if err != nil || s.GPUModel == "" {
		return "", err
	}
	return s.Key(), nil
}

// IndexedFinding is a finding with the position of the gate that produced it
// in spec.fleetGates.
type IndexedFinding struct {
	Index int
	verdict.FleetFinding
}

// JudgeFleet applies every gate to the nodes and returns each node's findings
// in gate order. A malformed gate is an error and nothing is judged.
//
// The caller passes only nodes on which the test produced a measurement (not
// Error, not Skipped): a node that measured nothing is already unjudged, and
// the gate must neither condemn it twice nor count it as a peer.
func JudgeFleet(gates []contract.FleetGateSpec, nodes []FleetNode) (map[string][]IndexedFinding, error) {
	out := map[string][]IndexedFinding{}
	if len(gates) == 0 {
		return out, nil
	}
	seen := map[string]bool{}
	for _, n := range nodes {
		if seen[n.Node] {
			return nil, fmt.Errorf("node %q appears twice; a fleet gate takes one result per node", n.Node)
		}
		seen[n.Node] = true
	}
	for i, spec := range gates {
		g, err := verdict.FleetGateFromSpec(spec)
		if err != nil {
			return nil, err
		}
		var pvs []verdict.PeerValue
		for _, n := range nodes {
			if n.Group == "" {
				out[n.Node] = append(out[n.Node], IndexedFinding{i, verdict.FleetFinding{
					Node: n.Node, Metric: g.Metric, Outcome: verdict.FleetNotEvaluated,
					Reason: "the node reported no GPU model (gpuName), so its peers cannot be chosen",
				}})
				continue
			}
			pv := verdict.PeerValue{Node: n.Node, Group: n.Group, Value: n.Metrics[g.Metric]}
			for _, u := range n.Unmeasurable {
				if u == g.Metric {
					pv.Unmeasurable = true
				}
			}
			pvs = append(pvs, pv)
		}
		if len(pvs) == 0 {
			continue
		}
		found, err := verdict.EvaluateFleet(g, pvs)
		if err != nil {
			return nil, err
		}
		for _, f := range found {
			out[f.Node] = append(out[f.Node], IndexedFinding{i, f})
		}
	}
	for _, fs := range out {
		sort.SliceStable(fs, func(a, b int) bool { return fs[a].Index < fs[b].Index })
	}
	return out, nil
}

// ErrNoBaselineLookup is returned by ResolveThresholds' callers when a profile
// asks for fromBaseline and the dispatcher was given nowhere to look.
var ErrNoBaselineLookup = errors.New("a threshold uses fromBaseline and no baseline source was given")

// MetricKey is the baseline metric a fromBaseline threshold reads by default:
// this execution's test name and the threshold's metric, with the variant
// suffix when the execution is a variant cell — the same compare.Key a result
// of this execution produces.
func MetricKey(test string, axes map[string]string, metric string) string {
	return compare.Key(contract.TestResult{Name: test, VariantAxes: axes}, metric)
}
