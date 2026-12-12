// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

// The facility ceiling (#761): a cluster-wide bound on burn-in load per power
// domain, across every BurnInRun. See loadshaping.go for where it sits and
// BurnInFacilityCeilingSpec for what it means.
//
// # What counts as loaded
//
// A node is loaded while ANY run has a live runner pod on it, or still owes it
// a result. The first is read from the apiserver through the uncached reader,
// so a pod another run created a moment ago is counted; the reconciler runs one
// reconcile at a time, so two runs can never both see the same headroom. The
// second is holdingNodes over every running BurnInRun: between two segments of
// a soak the node is drawing idle power, but it is not capacity another run may
// take — that run would then make the soak wait, which is the gap the
// interlock was taught never to open (CLAUDE.md, "Cordoning follows the wave").
//
// # Failing closed
//
// Whatever the ceiling cannot account for, it does not admit: a governed node
// without the topology label, a node whose power-watts annotation does not parse,
// a node it cannot find. The launch waits and the run's FacilityCeiling
// condition names the reason, which a person can fix; a rack taken past its
// feed by a number nobody could read cannot be undone.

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
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// +kubebuilder:rbac:groups=burnin.glimmer.ai,resources=burninfacilityceilings,verbs=list;watch

const (
	// conditionFacilityCeiling is False while a run's next launch is held by a
	// ceiling, and True once a held launch has been admitted. A run no ceiling
	// ever held does not carry it.
	conditionFacilityCeiling = "FacilityCeiling"
)

// powerWattsAnnotation on a Node is the draw, in whole watts, the ceiling
// counts for it under burn-in load, overriding the ceiling's nodeWatts.
func powerWattsAnnotation() string { return identity.Key("power-watts") }

// facilityAdmits says whether run may launch on nodes now, and if not, why. No
// ceilings, or no ceiling CRD installed, admits everything.
//
// Two things must both hold: the launch keeps every ceiling, and no run that
// has been waiting LONGER for room in one of the same power domains is still
// waiting (see olderWaiter). The second is what makes the waiting fair: without
// it, every pass of every held run races for the next free slot, and a unit
// that needs two nodes loses every race to units that need one, forever.
func (r *BurnInRunReconciler) facilityAdmits(ctx context.Context, run *burninv1alpha1.BurnInRun,
	nodes []string) (bool, string, error) {
	var ceilings burninv1alpha1.BurnInFacilityCeilingList
	if err := r.List(ctx, &ceilings); err != nil {
		if apimeta.IsNoMatchError(err) {
			// An operator upgraded without the new CRD: nobody can have
			// configured a ceiling, so there is none to keep.
			return true, "", nil
		}
		return false, "", err
	}
	if len(ceilings.Items) == 0 {
		return true, "", nil
	}
	var runs burninv1alpha1.BurnInRunList
	if err := r.List(ctx, &runs); err != nil {
		return false, "", err
	}
	loaded, err := r.loadedNodes(ctx, runs.Items)
	if err != nil {
		return false, "", err
	}
	// A ramp reads other runs' loaded-since stamps, which a cache that has not
	// caught up with a cordon made a moment ago would miss, so the nodes are
	// read uncached whenever a ceiling ramps — the rack ramp's rule too.
	var nodeReader client.Reader = r.Client
	for i := range ceilings.Items {
		if ceilingRamps(&ceilings.Items[i]) {
			nodeReader = r.uncached()
			break
		}
	}
	var nodeList corev1.NodeList
	if err := nodeReader.List(ctx, &nodeList); err != nil {
		return false, "", err
	}
	byName := make(map[string]*corev1.Node, len(nodeList.Items))
	for i := range nodeList.Items {
		byName[nodeList.Items[i].Name] = &nodeList.Items[i]
	}
	sort.Slice(ceilings.Items, func(i, j int) bool { return ceilings.Items[i].Name < ceilings.Items[j].Name })
	share := runPowerPercent(ctx, run) // powershare.go
	for i := range ceilings.Items {
		if ok, why := ceilingAdmits(&ceilings.Items[i], byName, loaded, nodes, share); !ok {
			return false, why, nil
		}
		if ok, why := ceilingRampAdmits(&ceilings.Items[i], byName, loaded, nodes, r.now()); !ok {
			return false, why, nil
		}
	}
	if why := olderWaiter(run, runs.Items, ceilings.Items, byName, loaded, nodes, r.now()); why != "" {
		return false, why, nil
	}
	return true, "", nil
}

// waitingSince is when a run's current hold by a ceiling began: the
// LastTransitionTime of its FacilityCeiling=False condition, which the
// apiserver keeps for as long as the hold lasts. ok is false for a run that is
// not being held.
func waitingSince(run *burninv1alpha1.BurnInRun) (time.Time, bool) {
	c := apimeta.FindStatusCondition(run.Status.Conditions, conditionFacilityCeiling)
	if c == nil || c.Status != metav1.ConditionFalse {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Time, true
}

// waitsBefore orders two held runs: the one held first goes first, and a tie
// goes by namespace/name so every reconcile breaks it the same way.
func waitsBefore(a *burninv1alpha1.BurnInRun, aSince time.Time, b *burninv1alpha1.BurnInRun, bSince time.Time) bool {
	if !aSince.Equal(bSince) {
		return aSince.Before(bSince)
	}
	return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
}

// olderWaiter names a run that has waited longer than run for room in a power
// domain this launch would add load to, or returns "" when there is none.
//
// "Longer" is read from status (waitingSince), so it survives a manager
// restart. A run not yet held is treated as starting to wait now, so it queues
// behind every run already held. A waiter only claims the domains its own
// not-yet-loaded targets are in: a run waiting on another rack does not hold
// this one up. Suspended and cancelling runs launch nothing and claim nothing.
func olderWaiter(run *burninv1alpha1.BurnInRun, runs []burninv1alpha1.BurnInRun,
	ceilings []burninv1alpha1.BurnInFacilityCeiling, nodes map[string]*corev1.Node, loaded map[string]bool,
	candidates []string, now time.Time) string {
	mySince, held := waitingSince(run)
	if !held {
		mySince = now
	}
	var best *burninv1alpha1.BurnInRun
	var bestSince time.Time
	for i := range runs {
		w := &runs[i]
		if w.Namespace == run.Namespace && w.Name == run.Name {
			continue
		}
		if w.Status.Phase != burninv1alpha1.RunRunning || suspended(w) || cancelRequested(w) {
			continue
		}
		since, ok := waitingSince(w)
		if !ok || !waitsBefore(w, since, run, mySince) {
			continue
		}
		if best != nil && !waitsBefore(w, since, best, bestSince) {
			continue
		}
		p, ok, err := loadPlan(w)
		if err != nil || !ok {
			continue
		}
		if sharesADomain(ceilings, nodes, loaded, p.Targets, candidates) {
			best, bestSince = w, since
		}
	}
	if best == nil {
		return ""
	}
	return fmt.Sprintf("waiting behind BurnInRun %s/%s, held by a facility ceiling since %s for room in the same "+
		"power domain; held runs are admitted oldest first", best.Namespace, best.Name,
		bestSince.UTC().Format(time.RFC3339))
}

// sharesADomain says whether any not-yet-loaded node of theirs and any node
// this launch would add sit in the same domain of some ceiling governing both.
func sharesADomain(ceilings []burninv1alpha1.BurnInFacilityCeiling, nodes map[string]*corev1.Node,
	loaded map[string]bool, theirs, candidates []string) bool {
	for i := range ceilings {
		c := &ceilings[i]
		mine := map[string]bool{}
		for _, n := range candidates {
			if loaded[n] || !governs(c, nodes[n]) {
				continue
			}
			if d, ok := domainOf(c, nodes, n); ok {
				mine[d] = true
			}
		}
		for _, n := range theirs {
			if loaded[n] || !governs(c, nodes[n]) {
				continue
			}
			if d, ok := domainOf(c, nodes, n); ok && mine[d] {
				return true
			}
		}
	}
	return false
}

// loadedNodes is every node under burn-in load from any run: a live runner pod
// on it, or a result a running run still owes on it.
func (r *BurnInRunReconciler) loadedNodes(ctx context.Context, runs []burninv1alpha1.BurnInRun) (map[string]bool, error) {
	loaded := map[string]bool{}
	var pods corev1.PodList
	if err := r.uncached().List(ctx, &pods, client.HasLabels{labelRun()}); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !podLive(pod) {
			continue
		}
		node := pod.Spec.NodeName
		if node == "" {
			node = pod.Labels[labelNode()]
		}
		if node != "" {
			loaded[node] = true
		}
	}
	for i := range runs {
		if runs[i].Status.Phase != burninv1alpha1.RunRunning {
			continue
		}
		for node := range holdingNodes(&runs[i]) {
			loaded[node] = true
		}
	}
	return loaded, nil
}

// domainOf is the power domain a node is in under a ceiling: the value of its
// topology label, or "" for every node when the ceiling has no topologyKey.
// ok is false when the ceiling needs a label the node does not have, or the
// node cannot be seen.
func domainOf(c *burninv1alpha1.BurnInFacilityCeiling, nodes map[string]*corev1.Node, name string) (string, bool) {
	if c.Spec.TopologyKey == "" {
		return "", true
	}
	n := nodes[name]
	if n == nil {
		return "", false
	}
	v, ok := n.Labels[c.Spec.TopologyKey]
	return v, ok
}

// governs says whether a ceiling applies to a node. A node it cannot see is
// governed whenever the ceiling selects by label: it might match.
func governs(c *burninv1alpha1.BurnInFacilityCeiling, node *corev1.Node) bool {
	if len(c.Spec.NodeSelector) == 0 {
		return true
	}
	if node == nil {
		return true
	}
	for k, v := range c.Spec.NodeSelector {
		if node.Labels[k] != v {
			return false
		}
	}
	return true
}

// nodeWatts is what the ceiling counts, in watts, for a loaded node.
func nodeWatts(c *burninv1alpha1.BurnInFacilityCeiling, node *corev1.Node) (int64, error) {
	if node != nil {
		if raw, ok := node.Annotations[powerWattsAnnotation()]; ok {
			w, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if err != nil || w < 0 {
				return 0, fmt.Errorf("node %s has %s=%q, which is not a non-negative whole number of watts", node.Name,
					powerWattsAnnotation(), raw)
			}
			return w, nil
		}
	}
	if c.Spec.NodeWatts == nil {
		name := "(unknown node)"
		if node != nil {
			name = node.Name
		}
		return 0, fmt.Errorf("node %s has no %s annotation and the ceiling sets no nodeWatts",
			name, powerWattsAnnotation())
	}
	return *c.Spec.NodeWatts, nil
}

// ceilingAdmits says whether one ceiling admits launching on candidates while
// loaded are under load. share is the launching run's share of a node's draw;
// a loaded node counts at its own load-percent stamp (powershare.go). Pure, so
// every case is a table row.
func ceilingAdmits(c *burninv1alpha1.BurnInFacilityCeiling, nodes map[string]*corev1.Node,
	loaded map[string]bool, candidates []string, share int) (bool, string) {
	refuse := func(format string, a ...any) (bool, string) {
		return false, fmt.Sprintf("BurnInFacilityCeiling %s: "+format, append([]any{c.Name}, a...)...)
	}

	// The nodes this launch would ADD to the load, per domain. A node already
	// loaded — this run's own next segment, say — adds nothing.
	adding := map[string][]string{}
	for _, name := range candidates {
		if loaded[name] || !governs(c, nodes[name]) {
			continue
		}
		if nodes[name] == nil && (len(c.Spec.NodeSelector) > 0 || c.Spec.TopologyKey != "") {
			return refuse("node %s is not in the cluster, so its power domain is unknown", name)
		}
		d, ok := domainOf(c, nodes, name)
		if !ok {
			return refuse("node %s has no %s label, so its power domain is unknown", name, c.Spec.TopologyKey)
		}
		adding[d] = append(adding[d], name)
	}
	if len(adding) == 0 {
		return true, ""
	}

	domains := make([]string, 0, len(adding))
	for d := range adding {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	for _, d := range domains {
		var current []string
		for name := range loaded {
			if !governs(c, nodes[name]) {
				continue
			}
			if nd, ok := domainOf(c, nodes, name); ok && nd == d {
				current = append(current, name)
			}
		}
		sort.Strings(current)
		where := "the cluster"
		if c.Spec.TopologyKey != "" {
			where = fmt.Sprintf("%s=%s", c.Spec.TopologyKey, d)
		}
		if m := c.Spec.MaxLoadedNodes; m != nil && len(current)+len(adding[d]) > int(*m) {
			return refuse("%s has %d node(s) under burn-in load of at most %d; %s would take it to %d — waiting",
				where, len(current), *m, strings.Join(adding[d], ","), len(current)+len(adding[d]))
		}
		if c.Spec.MaxWatts != nil {
			var sum int64
			for _, name := range current {
				w, err := nodeWatts(c, nodes[name])
				if err != nil {
					return refuse("%s — the draw cannot be bounded, so nothing more is admitted", err.Error())
				}
				sum += scaledWatts(w, loadPercentOf(nodes[name]))
			}
			for _, name := range adding[d] {
				w, err := nodeWatts(c, nodes[name])
				if err != nil {
					return refuse("%s — the draw cannot be bounded, so nothing more is admitted", err.Error())
				}
				sum += scaledWatts(w, share)
			}
			if sum > *c.Spec.MaxWatts {
				return refuse("%s would carry %d W of burn-in load with %s, over its %d W — waiting",
					where, sum, strings.Join(adding[d], ","), *c.Spec.MaxWatts)
			}
		}
	}
	return true, ""
}

// ceilingRamps says whether a ceiling stages its domains' load.
func ceilingRamps(c *burninv1alpha1.BurnInFacilityCeiling) bool {
	return c.Spec.RampNodesPer != nil && *c.Spec.RampNodesPer > 0 &&
		c.Spec.RampIntervalSeconds != nil && *c.Spec.RampIntervalSeconds > 0
}

// ceilingRampAdmits says whether launching on candidates keeps every domain of
// a ramping ceiling within its ramp: no more than rampNodesPer nodes of one
// domain brought to load within any rampIntervalSeconds, counting every run.
//
// This is what the per-rack ramp cannot see. Each rack's ramp counts its own
// rack, so N racks ramping at once in one row step that row up N times as fast
// as any one of them allows; counted over the ceiling's domain, the racks share
// one ramp. A node's step is its loaded-since stamp, which a run writes in the
// same update as its cordon; a held node without one counts as loaded long ago,
// as it does for the rack ramp. Pure, so every case is a table row.
func ceilingRampAdmits(c *burninv1alpha1.BurnInFacilityCeiling, nodes map[string]*corev1.Node,
	loaded map[string]bool, candidates []string, now time.Time) (bool, string) {
	if !ceilingRamps(c) {
		return true, ""
	}
	step := int(*c.Spec.RampNodesPer)
	interval := time.Duration(*c.Spec.RampIntervalSeconds) * time.Second

	adding := map[string][]string{}
	for _, name := range candidates {
		if loaded[name] || !governs(c, nodes[name]) {
			continue
		}
		d, ok := domainOf(c, nodes, name)
		if !ok {
			// ceilingAdmits has already refused this; never admit it here.
			return false, fmt.Sprintf("BurnInFacilityCeiling %s: node %s has no power domain", c.Name, name)
		}
		adding[d] = append(adding[d], name)
	}
	if len(adding) == 0 {
		return true, ""
	}

	since := now.Add(-interval)
	recent := map[string][]string{}
	for name, n := range nodes {
		if n.Annotations[burninv1alpha1.AnnotationCordonOwner] == "" || !governs(c, n) {
			continue
		}
		at, ok := loadedSince(n)
		if !ok || !at.After(since) {
			continue
		}
		if d, ok := domainOf(c, nodes, name); ok {
			if _, touched := adding[d]; touched {
				recent[d] = append(recent[d], name)
			}
		}
	}

	domains := make([]string, 0, len(adding))
	for d := range adding {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	for _, d := range domains {
		if len(recent[d])+len(adding[d]) <= step {
			continue
		}
		where := "the cluster"
		if c.Spec.TopologyKey != "" {
			where = fmt.Sprintf("%s=%s", c.Spec.TopologyKey, d)
		}
		return false, fmt.Sprintf("BurnInFacilityCeiling %s: %s ramps at most %d node(s) to burn-in load per %s, "+
			"counting every run and every rack in it; %d were brought to load in the last %s and %s would make %d "+
			"— waiting for the ramp", c.Name, where, step, interval, len(recent[d]), interval,
			strings.Join(adding[d], ","), len(recent[d])+len(adding[d]))
	}
	return true, ""
}

// setFacilityCeilingCondition records a ceiling's decision on the run and says
// whether that changed its status. An admission is recorded only over an
// earlier hold, so runs no ceiling ever held carry nothing.
func setFacilityCeilingCondition(run *burninv1alpha1.BurnInRun, admitted bool, why string, now time.Time) bool {
	prev := apimeta.FindStatusCondition(run.Status.Conditions, conditionFacilityCeiling)
	cond := metav1.Condition{
		Type:               conditionFacilityCeiling,
		ObservedGeneration: run.Generation,
		LastTransitionTime: metav1.NewTime(now),
	}
	if admitted {
		if prev == nil || prev.Status == metav1.ConditionTrue {
			return false
		}
		cond.Status, cond.Reason = metav1.ConditionTrue, "Admitted"
		cond.Message = "the launch the facility ceiling held has been admitted"
	} else {
		cond.Status, cond.Reason = metav1.ConditionFalse, "Waiting"
		cond.Message = clampConditionMessage(why)
	}
	if prev != nil && prev.Status == cond.Status && prev.Reason == cond.Reason && prev.Message == cond.Message {
		return false
	}
	apimeta.SetStatusCondition(&run.Status.Conditions, cond)
	return true
}
