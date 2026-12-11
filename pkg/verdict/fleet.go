package verdict

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

// A fleet-relative gate judges a node against its PEERS IN THE SAME RUN rather
// than against a number somebody typed (#699). Identical parts, loaded in one
// window under one driver, should agree; a node that sits far outside what its
// siblings measured is worth pulling whatever the SKU's absolute figures are.
//
// THE RULE. Within one group (one hardware model, one run), take the values of
// every node that reported the metric and compute
//
//	median  = median of the values
//	scale   = max(1.4826 * MAD, MinRelScale * |median|)
//	z(node) = (value - median) / scale
//
// MAD is the median absolute deviation, and 1.4826 scales it to a normal SD, so
// z reads as "sigmas" on well-behaved data while one wild node can move neither
// the centre nor the spread: median and MAD tolerate up to half the group being
// bad. The node under judgement is part of its own peer set on purpose; leaving
// it out would make a tie between two halves decide differently per node. The
// MinRelScale floor keeps a group that agrees to the last digit from turning a
// 0.1% difference into dozens of sigmas; 2% is a judgement, not a measurement,
// and a site that has measured its own fleet should pin its own.
//
// A node is an OUTLIER when z falls beyond MaxRobustZ on the side the gate
// names (Low for a floor-like metric, High for a ceiling or fault count, Both
// when either direction is suspect). The default bound, 3.5, is Iglewicz and
// Hoaglin's recommendation for the modified z-score.
//
// FAIL-CLOSED RULES, the same ones Evaluate keeps:
//   - A node that did not report the metric, or reported something that is not
//     a finite number, is MISSING, and Missing is a failure: absence is not a
//     declaration. It is also left out of its group's peer set.
//   - A node whose runner positively declared the metric unmeasurable (n/a) is
//     NOT EVALUATED for this gate, and is never counted as a pass.
//   - A group with fewer than MinPeers usable values has no reference to judge
//     against, so every node in it is INSUFFICIENT_PEERS: reported, never a
//     pass. A dispatcher that must have the gate apply treats that as its own
//     Error; it is never a hardware Fail, because nothing about the part was
//     measured wrong.
//
// What a "group" is belongs to the caller: pkg/modelbaseline.Signature.Key is
// the intended grouping, so a mixed fleet is never judged across models.

// Tail says which side of the peer median is bad.
type Tail string

const (
	// TailLow flags a node unusually far BELOW its peers: a throughput, a
	// clock, a bandwidth.
	TailLow Tail = "Low"
	// TailHigh flags a node unusually far ABOVE its peers: a latency, a
	// temperature, a fault count.
	TailHigh Tail = "High"
	// TailBoth flags either side. A node measuring far better than identical
	// siblings is as likely a broken measurement as a better part.
	TailBoth Tail = "Both"
)

// Defaults for FleetGate. Each is documented on the rule above.
const (
	DefaultMaxRobustZ  = 3.5
	DefaultMinPeers    = 5
	DefaultMinRelScale = 0.02
	// MinPeersFloor is the least MinPeers a gate may ask for. With two values
	// the median is their mean and the MAD their half-difference, so each sits
	// exactly one MAD out and nothing can ever be an outlier.
	MinPeersFloor = 3
)

// FleetGate declares one fleet-relative gate. Zero numeric fields take the
// defaults above.
type FleetGate struct {
	Metric      string  `json:"metric"`
	Tail        Tail    `json:"tail"`
	MaxRobustZ  float64 `json:"maxRobustZ,omitempty"`
	MinPeers    int     `json:"minPeers,omitempty"`
	MinRelScale float64 `json:"minRelScale,omitempty"`
}

// withDefaults returns the gate with every zero field defaulted, or an error
// naming what is wrong with it. A malformed gate is a configuration error, not
// a verdict about any node.
func (g FleetGate) withDefaults() (FleetGate, error) {
	if strings.TrimSpace(g.Metric) == "" {
		return g, errors.New("fleet gate: metric must be set")
	}
	switch g.Tail {
	case TailLow, TailHigh, TailBoth:
	default:
		return g, fmt.Errorf("fleet gate %s: tail must be Low, High or Both, not %q", g.Metric, g.Tail)
	}
	if g.MaxRobustZ == 0 {
		g.MaxRobustZ = DefaultMaxRobustZ
	}
	if g.MinPeers == 0 {
		g.MinPeers = DefaultMinPeers
	}
	if g.MinRelScale == 0 {
		g.MinRelScale = DefaultMinRelScale
	}
	switch {
	case !(g.MaxRobustZ > 0) || math.IsInf(g.MaxRobustZ, 0):
		return g, fmt.Errorf("fleet gate %s: maxRobustZ must be a positive finite number", g.Metric)
	case g.MinPeers < MinPeersFloor:
		return g, fmt.Errorf("fleet gate %s: minPeers must be at least %d; fewer peers cannot outvote one bad node", g.Metric, MinPeersFloor)
	case !(g.MinRelScale > 0) || math.IsInf(g.MinRelScale, 0):
		return g, fmt.Errorf("fleet gate %s: minRelScale must be a positive finite fraction", g.Metric)
	}
	return g, nil
}

// PeerValue is one node's reported value for the gate's metric in this run.
type PeerValue struct {
	Node string
	// Group is the peer group, normally a hardware model signature key. Nodes
	// in different groups are never compared.
	Group string
	// Value is the metric exactly as the runner reported it. Empty means the
	// node did not report it.
	Value string
	// Unmeasurable is true when the runner positively declared the metric n/a
	// on this node (contract.TestResult.Unmeasurable).
	Unmeasurable bool
}

// FleetOutcome is a node's result under one fleet gate.
type FleetOutcome string

const (
	FleetInlier            FleetOutcome = "INLIER"
	FleetOutlier           FleetOutcome = "OUTLIER"
	FleetMissing           FleetOutcome = "MISSING"
	FleetNotEvaluated      FleetOutcome = "NOT_EVALUATED"
	FleetInsufficientPeers FleetOutcome = "INSUFFICIENT_PEERS"
)

// Failed reports whether the outcome fails the node. Only a measured outlier
// and a missing measurement do; NotEvaluated and InsufficientPeers are not
// passes either, which is why Passed is a separate question.
func (o FleetOutcome) Failed() bool { return o == FleetOutlier || o == FleetMissing }

// Passed reports whether the gate was applied and satisfied.
func (o FleetOutcome) Passed() bool { return o == FleetInlier }

// FleetFinding is one node's result under one gate, with the numbers it was
// decided on so the verdict can be re-derived by hand.
type FleetFinding struct {
	Node    string       `json:"node"`
	Group   string       `json:"group,omitempty"`
	Metric  string       `json:"metric"`
	Outcome FleetOutcome `json:"outcome"`
	// Value, Median, Scale and RobustZ are absent when they were not computed.
	Value   *float64 `json:"value,omitempty"`
	Median  *float64 `json:"median,omitempty"`
	MAD     *float64 `json:"mad,omitempty"`
	Scale   *float64 `json:"scale,omitempty"`
	RobustZ *float64 `json:"robustZ,omitempty"`
	// Peers is how many usable values the group had, the node's own included.
	Peers  int    `json:"peers"`
	Reason string `json:"reason"`
}

// EvaluateFleet applies one fleet-relative gate to one run's values. Findings
// come back ordered by group then node, one per input value. An error means the
// gate itself is malformed or a node appears twice in a group; no node is
// judged in that case.
func EvaluateFleet(g FleetGate, values []PeerValue) ([]FleetFinding, error) {
	g, err := g.withDefaults()
	if err != nil {
		return nil, err
	}
	type usable struct {
		idx int
		v   float64
	}
	groups := map[string][]usable{}
	seen := map[string]bool{}
	out := make([]FleetFinding, len(values))
	for i, pv := range values {
		key := pv.Group + "\x00" + pv.Node
		if seen[key] {
			return nil, fmt.Errorf("fleet gate %s: node %q appears twice in group %q; one run gives one value per node", g.Metric, pv.Node, pv.Group)
		}
		seen[key] = true
		f := FleetFinding{Node: pv.Node, Group: pv.Group, Metric: g.Metric}
		raw := strings.TrimSpace(pv.Value)
		switch {
		case pv.Unmeasurable:
			f.Outcome = FleetNotEvaluated
			f.Reason = "the runner declared " + g.Metric + " unmeasurable on this node"
		case raw == "":
			f.Outcome = FleetMissing
			f.Reason = g.Metric + " was not reported; a missing measurement never satisfies a gate"
		default:
			v, perr := strconv.ParseFloat(raw, 64)
			if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				f.Outcome = FleetMissing
				f.Reason = fmt.Sprintf("%s=%q is not a finite number", g.Metric, raw)
				break
			}
			f.Value = &v
			groups[pv.Group] = append(groups[pv.Group], usable{i, v})
		}
		out[i] = f
	}

	for _, members := range groups {
		vals := make([]float64, len(members))
		for i, m := range members {
			vals[i] = m.v
		}
		n := len(vals)
		if n < g.MinPeers {
			for _, m := range members {
				f := &out[m.idx]
				f.Peers = n
				f.Outcome = FleetInsufficientPeers
				f.Reason = fmt.Sprintf("%d node(s) in the group reported %s and the gate needs %d; there is no reference to judge against", n, g.Metric, g.MinPeers)
			}
			continue
		}
		med := stats.Median(vals)
		mad := stats.MAD(vals)
		scale := math.Max(stats.MADToSigma*mad, g.MinRelScale*math.Abs(med))
		for _, m := range members {
			f := &out[m.idx]
			f.Peers = n
			f.Median, f.MAD, f.Scale = fleetPtr(med), fleetPtr(mad), fleetPtr(scale)
			z := robustZ(m.v, med, scale)
			if !math.IsInf(z, 0) {
				// JSON has no infinity; the reason still says "+Inf".
				f.RobustZ = fleetPtr(z)
			}
			if beyond(z, g.Tail, g.MaxRobustZ) {
				f.Outcome = FleetOutlier
				f.Reason = fmt.Sprintf("%s=%s is %s robust sigmas from the median %s of %d peers (bound %s, tail %s)",
					g.Metric, fleetNum(m.v), fleetNum(z), fleetNum(med), n, fleetNum(g.MaxRobustZ), g.Tail)
			} else {
				f.Outcome = FleetInlier
				f.Reason = fmt.Sprintf("%s=%s is within %s robust sigmas of the median %s of %d peers",
					g.Metric, fleetNum(m.v), fleetNum(g.MaxRobustZ), fleetNum(med), n)
			}
		}
	}

	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Group != out[b].Group {
			return out[a].Group < out[b].Group
		}
		return out[a].Node < out[b].Node
	})
	return out, nil
}

// robustZ is (x - median) / scale. A zero scale happens only when the median is
// zero and at least half the group is exactly zero: a value on the median is
// then z 0 and any other value is infinitely far out, which is the honest
// reading of "every peer measured exactly zero and this one did not".
func robustZ(x, med, scale float64) float64 {
	d := x - med
	if scale == 0 {
		switch {
		case d > 0:
			return math.Inf(1)
		case d < 0:
			return math.Inf(-1)
		}
		return 0
	}
	return d / scale
}

func beyond(z float64, t Tail, bound float64) bool {
	switch t {
	case TailLow:
		return z < -bound
	case TailHigh:
		return z > bound
	}
	return math.Abs(z) > bound
}

func fleetPtr(v float64) *float64 { return &v }

func fleetNum(v float64) string { return strconv.FormatFloat(v, 'g', 6, 64) }

// FleetGateFromSpec converts the API's form of a fleet gate, whose numbers are
// decimal strings, into a FleetGate. Empty strings and zero take the defaults.
func FleetGateFromSpec(s contract.FleetGateSpec) (FleetGate, error) {
	g := FleetGate{Metric: s.Metric, Tail: Tail(s.Tail), MinPeers: int(s.MinPeers)}
	for _, f := range []struct {
		name, raw string
		dst       *float64
	}{{"maxRobustZ", s.MaxRobustZ, &g.MaxRobustZ}, {"minRelScale", s.MinRelScale, &g.MinRelScale}} {
		if strings.TrimSpace(f.raw) == "" {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(f.raw), 64)
		if err != nil {
			return g, fmt.Errorf("fleet gate %s: %s %q is not a number", s.Metric, f.name, f.raw)
		}
		*f.dst = v
	}
	return g.withDefaults()
}

// FleetRecord maps one finding onto the result vocabulary both dispatchers
// record: an outlier is a Measurement violation of kind FleetOutlier, a missing
// value the same NotReported violation a threshold gives, and a node that was
// not judged a NotEvaluated entry. An inlier records nothing: Applied indexes
// spec.thresholds, and a fleet gate is not one of them. index is the gate's
// position in spec.fleetGates.
func FleetRecord(index int, f FleetFinding) (*contract.Violation, *contract.NotEvaluated) {
	switch f.Outcome {
	case FleetOutlier:
		return &contract.Violation{Index: int32(index), Metric: f.Metric, Cause: string(contract.KindFleetOutlier.Cause()),
			Kind: string(contract.KindFleetOutlier), Reason: "fleet gate: " + f.Reason}, nil
	case FleetMissing:
		return &contract.Violation{Index: int32(index), Metric: f.Metric, Cause: string(contract.KindNotReported.Cause()),
			Kind: string(contract.KindNotReported), Reason: "fleet gate: " + f.Reason}, nil
	case FleetNotEvaluated, FleetInsufficientPeers:
		return nil, &contract.NotEvaluated{Metric: f.Metric, Reason: "fleet gate " + string(f.Outcome) + ": " + f.Reason}
	}
	return nil, nil
}
