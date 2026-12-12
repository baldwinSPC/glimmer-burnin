package controller

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Topology below the rack: scale-up domains, fabric rails, power feeds.
//
// Each is a node label or annotation (api/v1alpha1/topology.go), read here and
// never written. Two things use them:
//
//   - Rack-scope verdicts roll the same trays up per domain, per rail and per
//     feed (status.topologyVerdicts), by the rack verdict's fail-closed rule.
//   - checkScaleUpDomains, at start and before anything is held: a Pair or
//     Group with scaleUpDomain: Same must sit inside one domain, and a Rack or
//     Group run must not take only part of one.

// maxSplitNamed bounds how many untargeted domain members a refusal names.
const maxSplitNamed = 8

// topologyGroups collects targeted trays by domain, rail and feed, in target
// order, for the verdicts pinned at start.
type topologyGroups struct {
	order []topologyGroupKey
	trays map[topologyGroupKey][]burninv1alpha1.RackTray
}

type topologyGroupKey struct {
	kind burninv1alpha1.TopologyKind
	name string
}

// place puts one tray in every group its node names.
func (g *topologyGroups) place(node *corev1.Node, tray burninv1alpha1.RackTray) {
	add := func(kind burninv1alpha1.TopologyKind, name string) {
		if g.trays == nil {
			g.trays = map[topologyGroupKey][]burninv1alpha1.RackTray{}
		}
		k := topologyGroupKey{kind, name}
		if _, ok := g.trays[k]; !ok {
			g.order = append(g.order, k)
		}
		g.trays[k] = append(g.trays[k], tray)
	}
	if d := node.Labels[burninv1alpha1.LabelScaleUpDomainKey()]; d != "" {
		add(burninv1alpha1.TopologyScaleUpDomain, d)
	}
	for _, rail := range burninv1alpha1.ParseTopologyList(node.Annotations[burninv1alpha1.AnnotationFabricRailsKey()]) {
		add(burninv1alpha1.TopologyFabricRail, rail)
	}
	for _, feed := range burninv1alpha1.ParseTopologyList(node.Annotations[burninv1alpha1.AnnotationPowerFeedsKey()]) {
		add(burninv1alpha1.TopologyPowerFeed, feed)
	}
}

// topologyKindOrder is the order verdicts are listed in: domain, rail, feed.
var topologyKindOrder = map[burninv1alpha1.TopologyKind]int{
	burninv1alpha1.TopologyScaleUpDomain: 0,
	burninv1alpha1.TopologyFabricRail:    1,
	burninv1alpha1.TopologyPowerFeed:     2,
}

// verdicts is one Pending verdict per (test, group), sorted by kind then
// name. Nil when no target names a domain, rail or feed.
func (g *topologyGroups) verdicts(tests []string) []burninv1alpha1.TopologyVerdict {
	if len(g.order) == 0 {
		return nil
	}
	keys := append([]topologyGroupKey(nil), g.order...)
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].kind != keys[j].kind {
			return topologyKindOrder[keys[i].kind] < topologyKindOrder[keys[j].kind]
		}
		return keys[i].name < keys[j].name
	})
	out := make([]burninv1alpha1.TopologyVerdict, 0, len(tests)*len(keys))
	for _, test := range tests {
		for _, k := range keys {
			out = append(out, burninv1alpha1.TopologyVerdict{
				Test:  test,
				Kind:  k.kind,
				Name:  k.name,
				Phase: burninv1alpha1.RunPending,
				Trays: append([]burninv1alpha1.RackTray(nil), g.trays[k]...),
			})
		}
	}
	return out
}

// checkScaleUpDomains refuses, before anything is held, a run whose targets
// do not respect the scale-up domains their nodes are labelled with:
//
//   - a Pair or Group test with scaleUpDomain: Same whose targets are not all
//     in one domain, or include a node with no domain label (it cannot be
//     shown to share one). Such a test is written to measure the scale-up
//     fabric; across two domains it would measure the scale-out one instead
//     and report it under the wrong name.
//   - a Rack- or Group-scope test whose targets take only PART of a domain.
//     A domain's trays share one NVLink/XGMI fabric, so a collective or a
//     rack burn-in on part of it shares that fabric with whatever runs on the
//     rest, and the domain would be judged without the trays left out.
//
// Domain membership is read uncached: a node listed from a stale cache could
// hide a member and let a split through.
func (r *BurnInRunReconciler) checkScaleUpDomains(ctx context.Context, p *plan) error {
	var same, whole []plannedTest
	for _, t := range p.Tests {
		switch t.Spec.Scope {
		case burninv1alpha1.ScopePair, burninv1alpha1.ScopeGroup:
			if t.Spec.ScaleUpDomain == burninv1alpha1.ScaleUpDomainSame {
				same = append(same, t)
			}
		}
		if t.Spec.Scope == burninv1alpha1.ScopeRack || t.Spec.Scope == burninv1alpha1.ScopeGroup {
			whole = append(whole, t)
		}
	}
	if len(same) == 0 && len(whole) == 0 {
		return nil
	}

	domainOf := make(map[string]string, len(p.Targets))
	for _, name := range p.Targets {
		var node corev1.Node
		if err := r.Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
			return fmt.Errorf("read target node %s for its scale-up domain: %w", name, err)
		}
		domainOf[name] = node.Labels[burninv1alpha1.LabelScaleUpDomainKey()]
	}

	for _, t := range same {
		if err := sameDomain(t, p.Targets, domainOf); err != nil {
			return err
		}
	}
	if len(whole) == 0 {
		return nil
	}

	targeted := make(map[string]bool, len(p.Targets))
	var domains []string
	for _, name := range p.Targets {
		targeted[name] = true
		if d := domainOf[name]; d != "" && !slices.Contains(domains, d) {
			domains = append(domains, d)
		}
	}
	sort.Strings(domains)
	for _, d := range domains {
		var members corev1.NodeList
		if err := r.uncached().List(ctx, &members,
			client.MatchingLabels{burninv1alpha1.LabelScaleUpDomainKey(): d}); err != nil {
			return err
		}
		var left []string
		for _, n := range members.Items {
			if !targeted[n.Name] {
				left = append(left, n.Name)
			}
		}
		if len(left) == 0 {
			continue
		}
		sort.Strings(left)
		named := left
		if len(named) > maxSplitNamed {
			named = named[:maxSplitNamed]
		}
		more := ""
		if extra := len(left) - len(named); extra > 0 {
			more = fmt.Sprintf(" and %d more", extra)
		}
		return fmt.Errorf(
			"test %q is %s scope, but this run targets only part of scale-up domain %q (%s=%s): %s%s "+
				"in it are not targeted — a scale-up domain's nodes share one NVLink/XGMI fabric, so testing part "+
				"of it shares that fabric with whatever runs on the rest, and judges the domain without them; "+
				"target the whole domain (for example spec.target.nodeSelector %s: %s)",
			whole[0].Name, whole[0].Spec.Scope, d, burninv1alpha1.LabelScaleUpDomainKey(), d,
			strings.Join(named, ", "), more, burninv1alpha1.LabelScaleUpDomainKey(), d)
	}
	return nil
}

// sameDomain is the scaleUpDomain: Same rule for one Pair or Group test.
func sameDomain(t plannedTest, targets []string, domainOf map[string]string) error {
	var unlabelled []string
	byDomain := map[string][]string{}
	var domains []string
	for _, name := range targets {
		d := domainOf[name]
		if d == "" {
			unlabelled = append(unlabelled, name)
			continue
		}
		if _, ok := byDomain[d]; !ok {
			domains = append(domains, d)
		}
		byDomain[d] = append(byDomain[d], name)
	}
	if len(unlabelled) > 0 {
		return fmt.Errorf(
			"test %q is %s scope with scaleUpDomain: Same, but target node(s) %s carry no %s label, so they "+
				"cannot be shown to share a scale-up domain; label them, or set scaleUpDomain: Any",
			t.Name, t.Spec.Scope, strings.Join(unlabelled, ", "), burninv1alpha1.LabelScaleUpDomainKey())
	}
	if len(domains) > 1 {
		sort.Strings(domains)
		parts := make([]string, 0, len(domains))
		for _, d := range domains {
			parts = append(parts, fmt.Sprintf("%s (%s)", d, strings.Join(byDomain[d], ", ")))
		}
		return fmt.Errorf(
			"test %q is %s scope with scaleUpDomain: Same, but its targets span scale-up domains %s — across "+
				"domains it would measure the scale-out fabric, not the scale-up one; select one domain with "+
				"spec.target.nodeSelector %s: <domain>",
			t.Name, t.Spec.Scope, strings.Join(parts, "; "), burninv1alpha1.LabelScaleUpDomainKey())
	}
	return nil
}
