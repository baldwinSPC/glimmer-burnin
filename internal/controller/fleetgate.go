package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
	burninplan "github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// The operator's half of #699: the per-model baseline library and the
// fleet-relative gate. Everything that decides lives in pkg/plan,
// pkg/modelbaseline and pkg/verdict, shared with `burnin run`; this file only
// fetches BurnInBaselines and reads and writes the run's status. It is reached
// from burninrun_controller.go by exactly two lines: one at the end of
// resolveProfile, one at the top of finalize.

// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninbaselines,verbs=get;list;watch

// resolvePlanBaselines resolves every fromBaseline threshold in tests against
// the BurnInBaselines in the run's namespace, in place, before the plan is
// pinned, and refuses fleet gates no run could evaluate.
//
// A baseline that is absent is a config error (NotFound, wrapped, so the
// resolve grace period applies: it may simply not have been applied yet). One
// that cannot be READ for a cluster reason is returned as-is so it is retried,
// never latched as the run's verdict.
func (r *BurnInRunReconciler) resolvePlanBaselines(ctx context.Context, namespace string, tests []plannedTest) error {
	if err := refuseUnevaluableFleetGates(tests); err != nil {
		return err
	}
	entries := map[string]*burninv1alpha1.BurnInBaseline{}
	for _, t := range tests {
		for _, th := range t.Spec.Thresholds {
			if th.FromBaseline == nil || th.FromBaseline.Baseline == "" {
				continue
			}
			name := th.FromBaseline.Baseline
			if _, ok := entries[name]; ok {
				continue
			}
			var b burninv1alpha1.BurnInBaseline
			if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &b); err != nil {
				if apierrors.IsNotFound(err) {
					return fmt.Errorf("fromBaseline: BurnInBaseline %q: %w", name, err)
				}
				return err
			}
			entries[name] = &b
		}
	}
	return burninplan.ResolveFromBaseline(tests, func(name string) (*modelbaseline.Entry, string, error) {
		b := entries[name]
		if b == nil {
			return nil, "", fmt.Errorf("BurnInBaseline %q not found", name)
		}
		e, err := b.LibraryEntry()
		if err != nil {
			return nil, "", err
		}
		return e, b.Spec.ContentDigest, nil
	})
}

// refuseUnevaluableFleetGates refuses, at plan time, a fleet gate that is
// malformed or sits on a test whose results are not about one node.
func refuseUnevaluableFleetGates(tests []plannedTest) error {
	var bad []string
	for _, t := range tests {
		if len(t.Spec.FleetGates) == 0 {
			continue
		}
		if t.Spec.Scope != "" && t.Spec.Scope != burninv1alpha1.ScopeNode {
			bad = append(bad, fmt.Sprintf("test %q: fleetGates need Node scope; a %s result is about a link or a collective, not a part", t.Name, t.Spec.Scope))
			continue
		}
		for i, g := range t.Spec.FleetGates {
			if _, err := verdict.FleetGateFromSpec(g); err != nil {
				bad = append(bad, fmt.Sprintf("test %q fleetGates[%d]: %v", t.Name, i, err))
			}
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("fleet gates that could never be evaluated, so the run is refused: %s", strings.Join(bad, "; "))
	}
	return nil
}

// applyFleetGates runs the plan's fleet gates over the run's settled results,
// in place, before the run's phase is decided. A node that is an outlier, or
// did not report the gated metric, has its result moved from Passed to Failed
// with the finding recorded as a Violation; a node that could not be judged
// gets a NotEvaluated entry and keeps its phase. A result that did not measure
// (Error, Skipped, Cancelled) is neither judged nor counted as a peer.
//
// Earlier per-test deliveries said Passed for a node this can fail: a fleet
// verdict needs every node's number, so it can only exist at run end, and the
// terminal envelope is the one that carries it.
func applyFleetGates(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) {
	// Every metric each node reported in this run, for its model evidence.
	byNode := map[string][]map[string]string{}
	for _, res := range run.Status.Results {
		if len(res.Nodes) == 1 {
			byNode[res.Nodes[0]] = append(byNode[res.Nodes[0]], res.Metrics)
		}
	}
	for _, t := range p.Tests {
		if len(t.Spec.FleetGates) == 0 {
			continue
		}
		var nodes []modelbaseline.FleetNode
		idx := map[string]int{}
		for i, res := range run.Status.Results {
			if res.Name != t.Name || res.IsSynthetic() || len(res.Nodes) != 1 ||
				(res.Phase != burninv1alpha1.RunPassed && res.Phase != burninv1alpha1.RunFailed) {
				continue
			}
			node := res.Nodes[0]
			group, err := modelbaseline.GroupOf(node, run.Status.Fingerprint[node], byNode[node]...)
			if err != nil {
				log.FromContext(ctx).Info("fleet gate: node model evidence is contradictory", "node", node, "err", err.Error())
				group = ""
			}
			idx[node] = i
			nodes = append(nodes, modelbaseline.FleetNode{Node: node, Group: group, Metrics: res.Metrics, Unmeasurable: res.Unmeasurable})
		}
		found, err := modelbaseline.JudgeFleet(t.Spec.FleetGates, nodes)
		if err != nil {
			// Refused at plan time; reaching here means the plan predates that
			// check. Say so on every result rather than pass silently.
			for _, i := range idx {
				res := &run.Status.Results[i]
				res.NotEvaluated = append(res.NotEvaluated, burninv1alpha1.NotEvaluated{Metric: "fleetGates", Reason: "fleet gates could not be evaluated: " + err.Error()})
			}
			continue
		}
		names := make([]string, 0, len(found))
		for n := range found {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			res := &run.Status.Results[idx[n]]
			for _, f := range found[n] {
				v, ne := verdict.FleetRecord(f.Index, f.FleetFinding)
				if ne != nil {
					res.NotEvaluated = append(res.NotEvaluated, burninv1alpha1.NotEvaluated{Metric: ne.Metric, Reason: ne.Reason})
				}
				if v == nil {
					continue
				}
				res.Violations = append(res.Violations, burninv1alpha1.Violation{
					Index: v.Index, Metric: v.Metric, Cause: v.Cause, Kind: v.Kind, Reason: v.Reason,
				})
				if res.Phase == burninv1alpha1.RunPassed {
					res.Phase = burninv1alpha1.RunFailed
					res.Message = v.Reason
				}
			}
		}
	}
}
