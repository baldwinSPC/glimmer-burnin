package controller

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Rack limits: the facility interlock counted where the facility counts.
//
// maxConcurrentNodes is one run's fan-out and admission keeps two runs off one
// node, but neither bounds the ROOM. Ten one-node runs against ten nodes behind
// the same PDUs are ten nodes at full power on one circuit, each run compliant.
// A rack — a node label value — is the unit a facility budgets power and
// cooling in, so the gate below counts nodes and watts per rack, across every
// run in the cluster.
//
// It lives on the same path as the cap: a unit of work starts only if BOTH this
// run's cap and every rack it touches have room. It never stops work already
// running, and lowering a limit only holds back new load.

// RackDefaults are the operator-wide rack limits, from the manager's flags.
// Zero values bound nothing. A run's spec.racks may tighten them, never loosen
// them.
type RackDefaults struct {
	// TopologyKey is the node label naming a node's rack. Empty means
	// burninv1alpha1.DefaultRackTopologyKey.
	TopologyKey string
	// MaxConcurrentNodesPerRack caps nodes under load per rack; 0 is no cap.
	MaxConcurrentNodesPerRack int32
	// PowerBudgetWatts caps summed draw per rack; 0 is no budget.
	PowerBudgetWatts int64
	// RampNodes and RampInterval stage a rack's load: at most RampNodes nodes
	// per rack brought to load within any RampInterval. Zero is no ramp.
	RampNodes    int32
	RampInterval time.Duration
}

// wave is the gate every unit of work passes before it may add load: this
// run's own cap, then the racks. It is the single place a run decides to put
// more heat in the room, whatever the scope.
//
// It is NOT the facility ceiling (BurnInFacilityCeiling). That gate, where it
// exists, runs after this one on the same launch path, and a unit starts only
// if both allow it; neither may ever admit what the other refused.
// TODO(facility-ceiling): wire the ceiling in after w.admits at each launch
// site; see TestARunIsAdmittedOnlyWhenBothTheCeilingAndItsRackLimitsAllow.
type wave struct {
	capNodes int
	racks    *rackGate
}

// admits reports whether a unit on `nodes` may start now, given the nodes this
// run already holds. A unit counts only the nodes it would ADD: a node already
// held for an earlier test is not a second slot.
func (w *wave) admits(busy map[string]bool, nodes []string) bool {
	need := 0
	for _, n := range nodes {
		if !busy[n] {
			need++
		}
	}
	if need == 0 {
		// Everything it needs is already held: no new load, nothing to gate.
		// This is also what keeps a lowered cap from stranding work on nodes
		// the run already has.
		return true
	}
	if len(busy)+need > w.capNodes {
		return false
	}
	return w.racks.admits(busy, nodes)
}

// rackPolicy is the limits in force for one run, operator and run combined.
type rackPolicy struct {
	key       string
	maxNodes  int   // 0: no node cap
	budget    int64 // 0: no power budget
	nodeWatts int64 // 0: no default per-node draw
	// rampNodes nodes per rampInterval may be brought to load in one rack.
	// The ramp is in force only when both are positive; checkRackFit refuses
	// a run left with only one of them.
	rampNodes    int
	rampInterval time.Duration
}

func (p rackPolicy) ramps() bool { return p.rampNodes > 0 && p.rampInterval > 0 }

func (p rackPolicy) active() bool { return p.maxNodes > 0 || p.budget > 0 || p.ramps() }

// rackKey is the label naming a node's rack for this run.
func (r *BurnInRunReconciler) rackKey(run *burninv1alpha1.BurnInRun) string {
	if run.Spec.Racks != nil && run.Spec.Racks.TopologyKey != "" {
		return run.Spec.Racks.TopologyKey
	}
	if r.Racks.TopologyKey != "" {
		return r.Racks.TopologyKey
	}
	return burninv1alpha1.DefaultRackTopologyKey
}

// rackPolicyFor combines the operator's limits with the run's. Where both set
// a limit the LOWER wins: the operator's flag is the facility's number, and a
// run may only be more careful than that.
func (r *BurnInRunReconciler) rackPolicyFor(run *burninv1alpha1.BurnInRun) rackPolicy {
	p := rackPolicy{
		key:      r.rackKey(run),
		maxNodes: int(r.Racks.MaxConcurrentNodesPerRack),
		budget:   r.Racks.PowerBudgetWatts,
	}
	if p.maxNodes < 0 {
		p.maxNodes = 0
	}
	if p.budget < 0 {
		p.budget = 0
	}
	if r.Racks.RampNodes > 0 {
		p.rampNodes = int(r.Racks.RampNodes)
	}
	if r.Racks.RampInterval > 0 {
		p.rampInterval = r.Racks.RampInterval
	}
	if rp := run.Spec.Racks; rp != nil {
		if v := rp.MaxConcurrentNodesPerRack; v != nil && *v > 0 && (p.maxNodes == 0 || int(*v) < p.maxNodes) {
			p.maxNodes = int(*v)
		}
		if v := rp.PowerBudgetWatts; v != nil && *v > 0 && (p.budget == 0 || *v < p.budget) {
			p.budget = *v
		}
		if v := rp.NodePowerWatts; v != nil && *v > 0 {
			p.nodeWatts = *v
		}
		// The more careful ramp wins: fewer nodes per step, a longer step.
		if v := rp.RampNodesPer; v != nil && *v > 0 && (p.rampNodes == 0 || int(*v) < p.rampNodes) {
			p.rampNodes = int(*v)
		}
		if v := rp.RampIntervalSeconds; v != nil && *v > 0 {
			if d := time.Duration(*v) * time.Second; d > p.rampInterval {
				p.rampInterval = d
			}
		}
	}
	return p
}

// loadedSince is when a held node was brought to load, from its
// burnin.glimmer.ai/loaded-since stamp. ok=false when it carries none or an
// unreadable one, which the ramp reads as "loaded long ago": the node is
// already drawing, so it is not a step still to come.
func loadedSince(node *corev1.Node) (time.Time, bool) {
	raw, ok := node.Annotations[burninv1alpha1.AnnotationLoadedSinceKey()]
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// nodeWatts is a node's estimated draw under burn-in: its annotation, else the
// run's default. ok=false means nobody has said, which the gate treats as
// "cannot be shown to fit" — a power budget that guessed would be no budget.
func (p rackPolicy) wattsOf(node *corev1.Node) (int64, bool) {
	if raw, ok := node.Annotations[burninv1alpha1.AnnotationNodePowerWattsKey()]; ok {
		if w, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && w > 0 {
			return w, true
		}
		// A malformed annotation is not a figure, and the run default must not
		// paper over it: somebody tried to say something specific about this
		// node and said it wrong.
		return 0, false
	}
	if p.nodeWatts > 0 {
		return p.nodeWatts, true
	}
	return 0, false
}

// rackOf is the rack a node is in under this policy. Unlabelled nodes share the
// empty rack.
func (p rackPolicy) rackOf(node *corev1.Node) string {
	return node.Labels[p.key]
}

// rackGate is one pass's view of rack load. Built once per pass and updated as
// the pass admits work, through the busy set it is handed.
type rackGate struct {
	policy rackPolicy
	// rack and watts are per node, for every node in every rack this run's
	// targets sit in. A watts entry of -1 is unknown. watts is the full-load
	// draw; share scales it (powershare.go): own for this run's nodes, and
	// foreignShare, from each node's stamp, for a node another owner holds.
	rack         map[string]string
	watts        map[string]int64
	own          int
	foreignShare map[string]int
	// foreign is, per rack, the nodes some OTHER owner held when the pass
	// began. This run's own holding comes from the busy set instead, so a node
	// it is about to release at the end of this pass does not block its next
	// target in the same rack for a whole poll interval.
	foreign map[string]map[string]bool
	// blocked names the first rack that held work back this pass, for the
	// condition. Empty when nothing was held back. blockedByRamp says it was
	// the ramp rather than a node cap or power budget.
	blocked       string
	blockedByRamp bool

	// The ramp's view. now is the pass's clock. loadedAt is, for every node
	// held by ANY run (this one included) in a listed rack, when it was
	// brought to load. admitted is the nodes this pass has brought to load
	// so far, which carry no stamp yet. nextStep is the earliest moment a
	// ramp step frees in a rack that held work back; zero when none did.
	now      time.Time
	loadedAt map[string]time.Time
	admitted map[string]bool
	nextStep time.Time
}

// newRackGate reads the racks this run's targets sit in. Nil when no rack limit
// is in force, which the caller treats as "no rack gate".
//
// THE RACK LISTS ARE UNCACHED. Their answer decides whether to put hardware
// past what it was budgeted for, which is the rule on APIReader: a cache that
// has not yet seen another run's cordon reports a rack with room that has none,
// and the run adds a node's worth of heat to a full circuit. Which rack each
// TARGET is in comes from the cache — a rack label does not move under a run,
// and one uncached Get per target per pass would cost a wide run more
// apiserver traffic than everything else it does.
func (r *BurnInRunReconciler) newRackGate(ctx context.Context, run *burninv1alpha1.BurnInRun, targets []string) (*rackGate, error) {
	policy := r.rackPolicyFor(run)
	if !policy.active() {
		return nil, nil
	}
	g := &rackGate{
		policy:       policy,
		rack:         map[string]string{},
		watts:        map[string]int64{},
		own:          runPowerPercent(ctx, run),
		foreignShare: map[string]int{},
		foreign:      map[string]map[string]bool{},
		now:          r.now(),
		loadedAt:     map[string]time.Time{},
		admitted:     map[string]bool{},
	}
	owner := cordonOwnerID(run)

	racks := map[string]bool{}
	for _, name := range targets {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			if client.IgnoreNotFound(err) == nil {
				// A target that does not exist puts no load anywhere; its
				// test fails to schedule and says so.
				continue
			}
			return nil, fmt.Errorf("read target node %s for rack limits: %w", name, err)
		}
		racks[policy.rackOf(&node)] = true
	}

	for rack := range racks {
		var nodes corev1.NodeList
		var sel labels.Selector
		if rack == "" {
			req, err := labels.NewRequirement(policy.key, selection.DoesNotExist, nil)
			if err != nil {
				return nil, fmt.Errorf("rack topology key %q: %w", policy.key, err)
			}
			sel = labels.NewSelector().Add(*req)
		} else {
			sel = labels.SelectorFromSet(labels.Set{policy.key: rack})
		}
		if err := r.uncached().List(ctx, &nodes, client.MatchingLabelsSelector{Selector: sel}); err != nil {
			return nil, fmt.Errorf("list nodes in rack %q: %w", rack, err)
		}
		held := map[string]bool{}
		for i := range nodes.Items {
			n := &nodes.Items[i]
			g.rack[n.Name] = rack
			if w, ok := policy.wattsOf(n); ok {
				g.watts[n.Name] = w
			} else {
				g.watts[n.Name] = -1
			}
			o := n.Annotations[burninv1alpha1.AnnotationCordonOwnerKey()]
			if o != "" && o != owner {
				held[n.Name] = true
				g.foreignShare[n.Name] = loadPercentOf(n)
			}
			if o != "" {
				if t, ok := loadedSince(n); ok {
					g.loadedAt[n.Name] = t
				}
			}
		}
		g.foreign[rack] = held
	}
	return g, nil
}

// admits reports whether starting a unit on `nodes` keeps every rack it touches
// within its limits, given what this run is already holding (busy). A nil gate
// admits everything.
func (g *rackGate) admits(busy map[string]bool, nodes []string) bool {
	if g == nil {
		return true
	}
	touched := map[string]bool{}
	for _, n := range nodes {
		if !busy[n] {
			if rack, ok := g.rack[n]; ok {
				touched[rack] = true
			}
		}
	}
	for _, rack := range sortedNames(touched) {
		load := map[string]bool{}
		for n := range g.foreign[rack] {
			load[n] = true
		}
		for n := range busy {
			if r, ok := g.rack[n]; ok && r == rack {
				load[n] = true
			}
		}
		for _, n := range nodes {
			if g.rack[n] == rack {
				load[n] = true
			}
		}
		if !g.fits(load) {
			if g.blocked == "" {
				g.blocked = rack
			}
			return false
		}
		if !g.rampAdmits(rack, busy, nodes) {
			if g.blocked == "" {
				g.blocked, g.blockedByRamp = rack, true
			}
			return false
		}
	}
	if g.policy.ramps() {
		if g.admitted == nil {
			g.admitted = map[string]bool{}
		}
		for _, n := range nodes {
			if !busy[n] {
				g.admitted[n] = true
			}
		}
	}
	return true
}

// rampAdmits reports whether bringing this unit's new nodes in `rack` to load
// keeps the rack within its ramp: no more than rampNodes nodes brought to load
// in any rampInterval, counting every run's nodes. When it does not, it
// records when the oldest recent step ages out, so the run wakes then rather
// than at the next poll.
func (g *rackGate) rampAdmits(rack string, busy map[string]bool, nodes []string) bool {
	if !g.policy.ramps() {
		return true
	}
	since := g.now.Add(-g.policy.rampInterval)
	recent := map[string]bool{}
	var oldest time.Time
	for n, at := range g.loadedAt {
		if g.rack[n] == rack && at.After(since) {
			recent[n] = true
			if oldest.IsZero() || at.Before(oldest) {
				oldest = at
			}
		}
	}
	for n := range g.admitted {
		if g.rack[n] == rack {
			recent[n] = true
			// Brought to load this pass: the step ages out a whole interval
			// from now.
			if oldest.IsZero() || g.now.Before(oldest) {
				oldest = g.now
			}
		}
	}
	for _, n := range nodes {
		if !busy[n] && g.rack[n] == rack {
			recent[n] = true
		}
	}
	if len(recent) <= g.policy.rampNodes {
		return true
	}
	if !oldest.IsZero() {
		next := oldest.Add(g.policy.rampInterval)
		if g.nextStep.IsZero() || next.Before(g.nextStep) {
			g.nextStep = next
		}
	}
	return false
}

// rampWake is how long until the ramp lets the rack that held work back take
// another step; zero when the ramp held nothing back.
func (g *rackGate) rampWake() time.Duration {
	if g == nil || g.nextStep.IsZero() {
		return 0
	}
	if d := g.nextStep.Sub(g.now); d > 0 {
		return d
	}
	return time.Second
}

// fits reports whether one rack's load is within the policy.
func (g *rackGate) fits(load map[string]bool) bool {
	if g.policy.maxNodes > 0 && len(load) > g.policy.maxNodes {
		return false
	}
	if g.policy.budget > 0 {
		var sum int64
		for n := range load {
			w := g.watts[n]
			if w < 0 {
				// Unknown draw counts as the whole budget: fail closed.
				return false
			}
			share, foreign := g.foreignShare[n]
			if !foreign {
				share = g.own
			}
			sum += scaledWatts(w, share)
		}
		if sum > g.policy.budget {
			return false
		}
	}
	return true
}

// rackName is how a rack is spelled in a message.
func rackName(key, rack string) string {
	if rack == "" {
		return fmt.Sprintf("(nodes without the %s label)", key)
	}
	return fmt.Sprintf("%s=%s", key, rack)
}

// applyRackCondition records whether rack limits held work back this pass, and
// reports whether the condition changed. It writes nothing when no rack limit
// is in force.
func (r *BurnInRunReconciler) applyRackCondition(run *burninv1alpha1.BurnInRun, g *rackGate) bool {
	if g == nil {
		return false
	}
	cond := metav1.Condition{
		Type:               burninv1alpha1.ConditionRackCapacity,
		Status:             metav1.ConditionTrue,
		Reason:             burninv1alpha1.ReasonRackWithinLimits,
		Message:            "nothing this run was ready to start was held back by a rack limit",
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(r.now()),
	}
	switch {
	case g.blocked != "" && g.blockedByRamp:
		cond.Status = metav1.ConditionFalse
		cond.Reason = burninv1alpha1.ReasonRackRamping
		cond.Message = clampConditionMessage(fmt.Sprintf(
			"waiting for rack %s to ramp: at most %d node(s) there may be brought to burn-in load per %s, "+
				"counting nodes loaded by every BurnInRun. Work resumes when the ramp allows the next step.",
			rackName(g.policy.key, g.blocked), g.policy.rampNodes, g.policy.rampInterval))
	case g.blocked != "":
		cond.Status = metav1.ConditionFalse
		cond.Reason = burninv1alpha1.ReasonRackSaturated
		cond.Message = clampConditionMessage(fmt.Sprintf(
			"waiting for rack %s: starting more burn-in load there would exceed %s, counting nodes held by "+
				"every BurnInRun. Work resumes as other runs release nodes in that rack.",
			rackName(g.policy.key, g.blocked), g.policy.describe()))
	}
	prev := apimeta.FindStatusCondition(run.Status.Conditions, cond.Type)
	if prev != nil && prev.Status == cond.Status && prev.Reason == cond.Reason && prev.Message == cond.Message {
		return false
	}
	apimeta.SetStatusCondition(&run.Status.Conditions, cond)
	return true
}

func (p rackPolicy) describe() string {
	var parts []string
	if p.maxNodes > 0 {
		parts = append(parts, fmt.Sprintf("%d node(s) per rack", p.maxNodes))
	}
	if p.budget > 0 {
		parts = append(parts, fmt.Sprintf("a %dW power budget per rack", p.budget))
	}
	return strings.Join(parts, " or ")
}

// checkRackFit refuses, at start, a run that no amount of waiting could ever
// fit: a target whose draw nobody has stated under a power budget, a node
// alone over the budget, or a Pair or Group whose nodes in one rack exceed the
// limits by themselves. Without this the run would sit Running forever with a
// RackSaturated condition that never clears, which looks like patience and is
// a misconfiguration.
func (r *BurnInRunReconciler) checkRackFit(ctx context.Context, run *burninv1alpha1.BurnInRun, p *plan) error {
	policy := r.rackPolicyFor(run)
	if (policy.rampNodes > 0) != (policy.rampInterval > 0) {
		return fmt.Errorf(
			"a rack ramp needs both a node count and an interval, but this run (with the operator's defaults) "+
				"has only %s; set spec.racks.rampNodesPer and spec.racks.rampIntervalSeconds together",
			map[bool]string{true: "rampNodesPer", false: "rampIntervalSeconds"}[policy.rampNodes > 0])
	}
	if !policy.active() {
		return nil
	}
	rackOf := map[string]string{}
	watts := map[string]int64{}
	share := powerPercent(p.Tests) // powershare.go
	for _, name := range p.Targets {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			if client.IgnoreNotFound(err) == nil {
				continue
			}
			return err
		}
		rackOf[name] = policy.rackOf(&node)
		if policy.budget > 0 {
			w, ok := policy.wattsOf(&node)
			if !ok {
				return fmt.Errorf(
					"rack power budget is %dW but node %s has no usable %s annotation and spec.racks.nodePowerWatts "+
						"is unset — a budget that has to guess a node's draw is not a budget",
					policy.budget, name, burninv1alpha1.AnnotationNodePowerWattsKey())
			}
			w = scaledWatts(w, share)
			if w > policy.budget {
				return fmt.Errorf("node %s draws %dW, more than the %dW rack power budget on its own",
					name, w, policy.budget)
			}
			watts[name] = w
		}
	}

	// A Pair or Group holds every one of its nodes at once, so they must fit in
	// their racks together or the unit can never start.
	unitWide := false
	for _, t := range p.Tests {
		if t.Spec.Scope == burninv1alpha1.ScopePair || t.Spec.Scope == burninv1alpha1.ScopeGroup {
			unitWide = true
			break
		}
	}
	if !unitWide {
		return nil
	}
	perRack := map[string][]string{}
	for _, n := range p.Targets {
		if rack, ok := rackOf[n]; ok {
			perRack[rack] = append(perRack[rack], n)
		}
	}
	racks := make([]string, 0, len(perRack))
	for rack := range perRack {
		racks = append(racks, rack)
	}
	sort.Strings(racks)
	for _, rack := range racks {
		nodes := perRack[rack]
		if policy.maxNodes > 0 && len(nodes) > policy.maxNodes {
			return fmt.Errorf(
				"a Pair or Group test holds all %d of its nodes in rack %s at once, but the rack limit is %d node(s); "+
					"it could never start", len(nodes), rackName(policy.key, rack), policy.maxNodes)
		}
		if policy.ramps() && len(nodes) > policy.rampNodes {
			return fmt.Errorf(
				"a Pair or Group test brings all %d of its nodes in rack %s to load at once, but the rack ramp allows %d "+
					"per %s; it could never start", len(nodes), rackName(policy.key, rack), policy.rampNodes, policy.rampInterval)
		}
		if policy.budget > 0 {
			var sum int64
			for _, n := range nodes {
				sum += watts[n]
			}
			if sum > policy.budget {
				return fmt.Errorf(
					"a Pair or Group test holds %dW in rack %s at once, over the %dW rack power budget; it could never start",
					sum, rackName(policy.key, rack), policy.budget)
			}
		}
	}
	return nil
}
