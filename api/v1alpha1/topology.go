package v1alpha1

import (
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// Rack topology below the rack: scale-up domains, fabric rails, power feeds.
//
// Like a rack, each is a fact ABOUT A NODE, written on the node by whoever
// knows it (a fleet inventory sync, an administrator, or for the scale-up
// domain the NodeFingerprint controller from the accelerator's own label), and
// read, never invented, by this operator. There is no topology object: a
// second source of truth beside the node would drift from the one the
// scheduler and every other tool already read.
//
// One key each:
//
//   - LabelScaleUpDomainKey(), a LABEL, because a node is in at most one scale-up
//     domain and a label can be selected on (spec.target.nodeSelector).
//   - AnnotationFabricRailsKey() and AnnotationPowerFeedsKey(), ANNOTATIONS, because a
//     node sits on several of each (one rail per NIC in a rail-optimised
//     fabric; an A and a B feed behind dual-corded PSUs) and a label value
//     cannot hold a list.

// LabelScaleUpDomainKey is a NODE label naming the scale-up domain a node
// belongs to: the set of nodes whose accelerators share one NVLink or XGMI
// fabric (for example one NVL72 rack's 18 compute trays). Nodes in one domain
// are tested together: a Rack- or Group-scope run whose targets take only part
// of a domain is refused at start, and a Pair or Group test with
// scaleUpDomain: Same runs only within one.
//
// The NodeFingerprint controller writes it when the node has none and the
// accelerator's discovery label already names the domain (the "gpu.clique"
// label of any vendor domain, e.g. one published by GPU feature discovery).
// It never overwrites a value that is already there, so an administrator's
// label wins; to re-derive it after recabling, remove it.
func LabelScaleUpDomainKey() string { return identity.Key("scale-up-domain") }

// LabelScaleUpDomain is LabelScaleUpDomainKey() under the default label domain.
//
// Deprecated: use LabelScaleUpDomainKey(); correct only for the default label domain.
const LabelScaleUpDomain = "burnin.glimmer.ai/scale-up-domain"

// AnnotationFabricRailsKey is a NODE annotation listing, comma-separated, the
// scale-out fabric rails the node's NICs are cabled to, for example
// "rail0,rail1,...,rail7". A Rack-scope test's trays are also rolled up into
// one verdict per rail (status.topologyVerdicts), so a fault shared by every
// tray on one rail reads as a rail rather than as N unrelated trays.
func AnnotationFabricRailsKey() string { return identity.Key("fabric-rails") }

// AnnotationFabricRails is AnnotationFabricRailsKey() under the default label domain.
//
// Deprecated: use AnnotationFabricRailsKey(); correct only for the default label domain.
const AnnotationFabricRails = "burnin.glimmer.ai/fabric-rails"

// AnnotationPowerFeedsKey is a NODE annotation listing, comma-separated, the
// power feeds (PDU or bus-bar circuits) the node draws from, for example
// "A,B". A Rack-scope test's trays are also rolled up into one verdict per
// feed (status.topologyVerdicts).
func AnnotationPowerFeedsKey() string { return identity.Key("power-feeds") }

// AnnotationPowerFeeds is AnnotationPowerFeedsKey() under the default label domain.
//
// Deprecated: use AnnotationPowerFeedsKey(); correct only for the default label domain.
const AnnotationPowerFeeds = "burnin.glimmer.ai/power-feeds"

// ScaleUpDomainPolicy constrains which scale-up domains a multi-node test may
// span.
// +kubebuilder:validation:Enum=Any;Same
type ScaleUpDomainPolicy string

const (
	// ScaleUpDomainAny constrains nothing. The default.
	ScaleUpDomainAny ScaleUpDomainPolicy = "Any"
	// ScaleUpDomainSame requires every node of the Pair or Group to carry the
	// same burnin.glimmer.ai/scale-up-domain label, refused at start otherwise
	// (including when a target has no such label: it cannot be shown to share
	// the domain).
	ScaleUpDomainSame ScaleUpDomainPolicy = "Same"
)

// TopologyKind names what a TopologyVerdict rolls trays up by.
// +kubebuilder:validation:Enum=ScaleUpDomain;FabricRail;PowerFeed
type TopologyKind string

const (
	// TopologyScaleUpDomain groups trays by LabelScaleUpDomainKey().
	TopologyScaleUpDomain TopologyKind = "ScaleUpDomain"
	// TopologyFabricRail groups trays by each rail in AnnotationFabricRailsKey().
	TopologyFabricRail TopologyKind = "FabricRail"
	// TopologyPowerFeed groups trays by each feed in AnnotationPowerFeedsKey().
	TopologyPowerFeed TopologyKind = "PowerFeed"
)

// TopologyVerdict is one Rack-scope test's verdict over the targeted trays
// in one scale-up domain, on one fabric rail or behind one power feed.
//
// It is the rack verdict's rule applied to a different grouping, and like it,
// it is derived from the trays' results and decides nothing on its own:
// Passed only if every tray in it passed, Failed if any failed, otherwise
// unjudged. A tray on two rails or two feeds counts in each. A tray with no
// domain label, rail or feed is simply in no verdict of that kind; its rack
// verdict still covers it. Membership is pinned when the run starts.
type TopologyVerdict struct {
	// Test is the planned test's name (with any variant suffix).
	Test string `json:"test"`
	// Kind is what the trays are grouped by.
	Kind TopologyKind `json:"kind"`
	// Name is the domain, rail or feed, as the node's label or annotation
	// spells it.
	Name string `json:"name"`
	// Phase follows the same rule as RackVerdict.Phase.
	Phase RunPhase `json:"phase"`
	// Trays is every targeted tray in the group, in target order.
	Trays []RackTray `json:"trays"`
	// Message says how many trays passed and names each dissenting tray.
	// +optional
	Message string `json:"message,omitempty"`
}

// ParseTopologyList reads a comma-separated rails or feeds annotation:
// entries trimmed, empty entries dropped, duplicates removed, order kept.
func ParseTopologyList(v string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
