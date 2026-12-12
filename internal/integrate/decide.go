// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package integrate turns a terminal burn-in envelope into the calls a
// provisioning or DCIM system understands.
//
// It is an ADAPTER layer over the envelope contract, not an operator feature:
// it imports pkg/contract and the standard library only, speaks each target's
// documented REST API over HTTPS, and writes nothing unless asked to. The
// operator stays free of these dependencies; this is what a site would
// otherwise write by hand around the webhook sink.
package integrate

import (
	"fmt"
	"sort"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Outcome is what an envelope lets a provisioning system conclude about one
// node. It is deliberately coarser than the envelope's phases: a target needs
// to know whether to promote, to hold, or to leave a node alone.
type Outcome string

const (
	// OutcomePassed is the ONLY outcome that may promote a node. See Decide for
	// everything that must be true before it is returned.
	OutcomePassed Outcome = "passed"
	// OutcomeFailed means a Measurement-cause violation implicated the node: the
	// hardware fell short of a bar applied to a real reading.
	OutcomeFailed Outcome = "failed"
	// OutcomeInconclusive means the run produced no verdict about this node's
	// hardware: an Error, a Cancelled run, a verdict that rested on Evidence or
	// a broken threshold, or a Passed that gated nothing. The node is UNJUDGED —
	// never promoted, and never condemned either.
	OutcomeInconclusive Outcome = "inconclusive"
	// OutcomeMeasured is a baseline run: it gated nothing, so its Passed
	// certifies nothing.
	OutcomeMeasured Outcome = "measured"
)

// Outcomes lists every outcome, for a target that must clear the others when it
// sets one.
var Outcomes = []Outcome{OutcomePassed, OutcomeFailed, OutcomeInconclusive, OutcomeMeasured}

// NodeVerdict is one node's conclusion from one terminal envelope.
type NodeVerdict struct {
	Node       string
	Outcome    Outcome
	Phase      string
	RunUID     string
	RunName    string
	Profile    string
	DeliveryID string
	SentAt     time.Time
	// Reasons are short human-readable grounds for the outcome. For humans only.
	Reasons []string
}

// IsTerminal reports whether the envelope is the delivery a consumer gates on:
// reason RunPhaseChanged with a terminal phase. Checkpoints and per-test
// deliveries are progress, never a verdict.
func IsTerminal(e *contract.Envelope) bool {
	if e.Reason != contract.ReasonPhaseChanged {
		return false
	}
	switch e.Phase {
	case "Passed", "Failed", "Error", "Cancelled", "Skipped":
		return true
	}
	return false
}

// Decide reduces a terminal envelope to one verdict per node.
//
// It FAILS CLOSED. A node is promoted only when the run itself Passed, the run
// was not a baseline, the node appears in at least one result, no result that
// involves it is anything but Passed, and at least one gate was actually applied
// to it — "nothing failed" is not "something was checked". Everything unclear is
// Inconclusive rather than Passed.
//
// A Failed node needs a Measurement violation (or a Failed result that lists no
// violations at all, as an older operator sent). A Failed result whose only
// violations are Evidence or Authoring does not condemn the hardware.
func Decide(e *contract.Envelope) ([]NodeVerdict, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	if !IsTerminal(e) {
		return nil, fmt.Errorf("not a terminal delivery (reason %s, phase %q)", e.Reason, e.Phase)
	}

	type acc struct {
		results, notPassed, applied int
		measurementFail             bool
		reasons                     []string
	}
	nodes := map[string]*acc{}
	get := func(n string) *acc {
		a := nodes[n]
		if a == nil {
			a = &acc{}
			nodes[n] = a
		}
		return a
	}

	syntheticError := false
	for _, r := range e.Results {
		if r.IsSynthetic() {
			if r.Phase != "Passed" {
				syntheticError = true
			}
			continue
		}
		for _, n := range r.Nodes {
			if n == "" {
				continue
			}
			a := get(n)
			a.results++
			a.applied += len(r.Applied)
			if r.Phase == "Passed" {
				continue
			}
			a.notPassed++
			if r.Phase == "Failed" && resultImplicatesHardware(r) {
				a.measurementFail = true
				a.reasons = append(a.reasons, fmt.Sprintf("%s failed", r.Name))
			} else {
				a.reasons = append(a.reasons, fmt.Sprintf("%s %s without a hardware verdict", r.Name, r.Phase))
			}
		}
	}
	// A node the plan targeted but no result names has not been measured at all.
	if e.Progress != nil {
		for _, n := range e.Progress.Nodes {
			if n != "" {
				get(n)
			}
		}
	}
	// A bare-metal CLI run has one node and names it in the run, not the results.
	if len(nodes) == 0 && e.Run.Namespace == "local" && e.Run.Name != "" {
		get(e.Run.Name)
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("envelope %s names no node: results carry none, progress carries none, and the run is not a local one", e.DeliveryID)
	}

	names := make([]string, 0, len(nodes))
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)

	var out []NodeVerdict
	for _, n := range names {
		a := nodes[n]
		v := NodeVerdict{
			Node: n, Phase: e.Phase, RunUID: e.Run.UID, RunName: e.Run.Name,
			Profile: e.Run.Profile, DeliveryID: e.DeliveryID, SentAt: e.SentAt,
			Reasons: a.reasons,
		}
		switch {
		case a.measurementFail:
			v.Outcome = OutcomeFailed
		case e.Phase != "Passed":
			v.Outcome = OutcomeInconclusive
			v.Reasons = append(v.Reasons, "run phase is "+e.Phase)
		case e.Baseline:
			v.Outcome = OutcomeMeasured
			v.Reasons = append(v.Reasons, "baseline run: nothing was gated")
		case syntheticError:
			v.Outcome = OutcomeInconclusive
			v.Reasons = append(v.Reasons, "the run carries a synthetic result that did not pass")
		case a.results == 0:
			v.Outcome = OutcomeInconclusive
			v.Reasons = append(v.Reasons, "no result covers this node")
		case a.notPassed > 0:
			v.Outcome = OutcomeInconclusive
		case a.applied == 0:
			v.Outcome = OutcomeInconclusive
			v.Reasons = append(v.Reasons, "no gate was applied to this node")
		default:
			v.Outcome = OutcomePassed
		}
		out = append(out, v)
	}
	return out, nil
}

// resultImplicatesHardware reports whether a Failed result says the hardware
// fell short. No violations at all is read as yes: a Failed verdict from a
// producer that predates violations is still a Failed verdict, and holding a
// node on it is the safe direction.
func resultImplicatesHardware(r contract.TestResult) bool {
	if len(r.Violations) == 0 {
		return true
	}
	for _, v := range r.Violations {
		if contract.Cause(v.Cause) == contract.CauseMeasurement {
			return true
		}
	}
	return false
}

// Latest keeps, per node, the verdict from the most recently sent envelope, and
// drops duplicate deliveries by deliveryId. A re-sent terminal envelope and a
// later re-run of the same node therefore resolve the same way however the
// files happen to be ordered on disk.
func Latest(envs []*contract.Envelope) (map[string]NodeVerdict, []error) {
	seen := map[string]bool{}
	sorted := append([]*contract.Envelope(nil), envs...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].SentAt.Before(sorted[j].SentAt) })

	out := map[string]NodeVerdict{}
	var errs []error
	for _, e := range sorted {
		if !IsTerminal(e) || seen[e.DeliveryID] {
			continue
		}
		seen[e.DeliveryID] = true
		vs, err := Decide(e)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, v := range vs {
			out[v.Node] = v
		}
	}
	return out, errs
}
