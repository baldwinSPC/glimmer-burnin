package v1alpha1

import "github.com/baldwinSPC/glimmer-burnin/pkg/identity"

// Racks and queueing.
//
// maxConcurrentNodes bounds one run's fan-out and admission stops two runs
// sharing a node. Neither says anything about the ROOM: ten single-node runs
// against ten nodes in one rack are ten nodes at full power behind one set of
// PDUs and breakers, and every run believes it is compliant. A rack is the unit
// a facility budgets power and cooling in, so it is the unit this interlock
// counts in.
//
// A rack is a NODE LABEL VALUE, not an object. Clusters already carry a
// topology label for the failure domain a node sits in, and a separate
// cluster-scoped object describing the same thing would be a second source of
// truth that drifts from the labels the scheduler actually reads.

// DefaultRackTopologyKey is the node label whose value names a node's rack when
// neither the run (spec.racks.topologyKey) nor the operator
// (--rack-topology-key) says otherwise.
//
// This constant is the single definition of the default; docs/concepts.md
// ("Per-rack limits") is the single description of it. A BurnInFacilityCeiling
// that bounds the same racks should use the same topologyKey.
//
// It is the well-known Kubernetes failure-domain label. On a cluster that
// labels zones rather than racks, set the key explicitly: a zone is a coarser
// unit, so the interlock still holds, it is merely stricter than it needs to be.
const DefaultRackTopologyKey = "topology.kubernetes.io/zone"

// AnnotationNodePowerWattsKey is written on a NODE by whoever knows its power
// draw under burn-in — a fleet inventory sync, or an administrator — as a
// decimal number of watts. It is read, never written, by this operator, and it
// overrides spec.racks.nodePowerWatts for that node.
func AnnotationNodePowerWattsKey() string { return identity.Key("power-watts") }

// AnnotationNodePowerWatts is AnnotationNodePowerWattsKey() under the default label domain.
//
// Deprecated: use AnnotationNodePowerWattsKey(); correct only for the default label domain.
const AnnotationNodePowerWatts = "burnin.glimmer.ai/power-watts"

// AnnotationLoadedSinceKey is written on a NODE, beside the cordon-owner stamp and
// in the same update, as the RFC3339 time at which a run cordoned it to put
// burn-in load on it. It is how the rack ramp (RackPolicy.RampNodesPer) tells
// a node that has just been brought to load from one that has been at load for
// an hour, across runs and across manager restarts, without a store of its
// own. It is removed with the stamp. A held node without it (an older operator,
// or other tooling using the same stamp) counts as loaded long ago: it is
// already drawing its power, so it is not a step still to come.
func AnnotationLoadedSinceKey() string { return identity.Key("loaded-since") }

// AnnotationLoadedSince is AnnotationLoadedSinceKey() under the default label domain.
//
// Deprecated: use AnnotationLoadedSinceKey(); correct only for the default label domain.
const AnnotationLoadedSince = "burnin.glimmer.ai/loaded-since"

// AnnotationLoadPercentKey is written on a NODE beside AnnotationLoadedSinceKey(),
// and removed with it, when the run holding the node counts less than the
// node's full-load draw: the run's largest per-step share of that draw, from
// its tests' powerPercent. Power gates count the node at that share of its
// draw. Absent or unreadable is 100: the whole draw.
func AnnotationLoadPercentKey() string { return identity.Key("load-percent") }

// AnnotationLoadPercent is AnnotationLoadPercentKey() under the default label domain.
//
// Deprecated: use AnnotationLoadPercentKey(); correct only for the default label domain.
const AnnotationLoadPercent = "burnin.glimmer.ai/load-percent"

// LabelTrayKey is a NODE label naming the tray (slot) a node occupies in its rack,
// for example "07". It is only used to name a tray in a Rack-scope verdict;
// a node without it is named by its node name. A compute tray is one node, so
// a tray and a node are the same unit of work.
func LabelTrayKey() string { return identity.Key("tray") }

// LabelTray is LabelTrayKey() under the default label domain.
//
// Deprecated: use LabelTrayKey(); correct only for the default label domain.
const LabelTray = "burnin.glimmer.ai/tray"

// RackPolicy bounds the burn-in load any one rack carries at once.
//
// Every limit here is counted across EVERY BurnInRun in the cluster, not only
// this one: a node held (cordoned) by any burn-in counts against its rack. A
// limit only stops THIS run from adding load; a run that sets none still adds
// to the count other runs see.
//
// Limits are read live, like maxConcurrentNodes. Lowering one never kills work
// already running — it stops new load from landing until the rack is back
// under it.
type RackPolicy struct {
	// TopologyKey is the node label whose value names a node's rack. Empty
	// uses the operator's --rack-topology-key, and then
	// topology.kubernetes.io/zone. Nodes WITHOUT the label are counted together
	// as one unnamed rack, which is the conservative reading: an unlabelled
	// node cannot be shown to be on a different circuit from another.
	// +optional
	TopologyKey string `json:"topologyKey,omitempty"`

	// MaxConcurrentNodesPerRack caps how many nodes in any one rack may be
	// under burn-in load at once, counting nodes held by every run. Unset uses
	// the operator's --max-concurrent-nodes-per-rack; when both are set the
	// LOWER wins, so a run can tighten the facility limit but never loosen it.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrentNodesPerRack *int32 `json:"maxConcurrentNodesPerRack,omitempty"`

	// PowerBudgetWatts caps the summed estimated draw of the nodes under
	// burn-in load in any one rack. Unset uses the operator's
	// --rack-power-budget-watts; when both are set the lower wins.
	//
	// A node's draw comes from its burnin.glimmer.ai/power-watts annotation,
	// else NodePowerWatts. A node whose draw is unknown FAILS CLOSED: this run
	// is refused at start if one of its own targets has no figure, and a
	// foreign node held in the rack with no figure is counted as the whole
	// budget.
	// +kubebuilder:validation:Minimum=1
	// +optional
	PowerBudgetWatts *int64 `json:"powerBudgetWatts,omitempty"`

	// NodePowerWatts is the estimated draw of one node under burn-in, used for
	// any node without a burnin.glimmer.ai/power-watts annotation. Only
	// consulted when a power budget is in force.
	// +kubebuilder:validation:Minimum=1
	// +optional
	NodePowerWatts *int64 `json:"nodePowerWatts,omitempty"`

	// RampNodesPer and RampIntervalSeconds stage how fast any one rack is
	// brought to load: at most RampNodesPer nodes in a rack may go from idle to
	// burn-in load within any RampIntervalSeconds, counting nodes loaded by
	// every BurnInRun. A rack therefore reaches full power in steps rather than
	// in one breaker-tripping transient, whatever the runs' own caps allow.
	//
	// Unset uses the operator's --rack-ramp-nodes and --rack-ramp-interval.
	// Where both set a value the more careful one wins: the FEWER nodes per
	// step and the LONGER interval. A ramp needs both halves once combined;
	// a run left with only one of them is refused at start rather than
	// guessing the other.
	//
	// A node counts from the moment a run cordons it for load (the node's
	// burnin.glimmer.ai/loaded-since stamp). Work already running is never
	// stopped, and a node a run already holds is not a new step.
	// +kubebuilder:validation:Minimum=1
	// +optional
	RampNodesPer *int32 `json:"rampNodesPer,omitempty"`
	// RampIntervalSeconds: see RampNodesPer.
	// +kubebuilder:validation:Minimum=1
	// +optional
	RampIntervalSeconds *int32 `json:"rampIntervalSeconds,omitempty"`
}

// AdmissionPolicy is what a run does when another active run already holds one
// of its targets.
// +kubebuilder:validation:Enum=Refuse;Queue
type AdmissionPolicy string

const (
	// AdmissionRefuse ends the run at once in Error, naming the run in the way.
	// The default for a run created by hand: an interactive run that silently
	// waits has an end time nobody can predict.
	AdmissionRefuse AdmissionPolicy = "Refuse"
	// AdmissionQueue leaves the run Pending, with the Admitted condition False
	// (reason Queued) and status.queuePosition saying how many runs are ahead
	// of it on its targets. It is admitted first-come first-served, per node,
	// as those runs finish. A run over a BurnInPolicy facility ceiling waits
	// the same way, for headroom, instead of being refused. The default for a
	// run a BurnInSchedule creates.
	AdmissionQueue AdmissionPolicy = "Queue"
)

const (
	// ReasonQueued: Admitted is False because another run holds a target and
	// spec.admission is Queue. The run is waiting, not refused.
	ReasonQueued = "Queued"
	// ReasonStartingDeadlineExceeded: a queued run waited past
	// spec.startingDeadlineSeconds and was refused.
	ReasonStartingDeadlineExceeded = "StartingDeadlineExceeded"

	// ConditionRackCapacity says whether the run's next unit of work fits in
	// its racks' node cap and power budget. False with reason RackSaturated
	// names the rack it is waiting on. Absent when no rack limit is in force.
	ConditionRackCapacity = "RackCapacity"
	// ReasonRackWithinLimits: nothing this run wanted to start was held back.
	ReasonRackWithinLimits = "WithinLimits"
	// ReasonRackSaturated: work is waiting for rack capacity to free up.
	ReasonRackSaturated = "RackSaturated"
	// ReasonRackRamping: work is waiting for the rack's ramp interval to
	// allow another node to be brought to load.
	ReasonRackRamping = "RackRamping"
)

// RackVerdict is one Rack-scope test's verdict over one rack.
//
// A Rack-scope test runs once per tray (node), exactly as a Node-scope test
// does, and each tray keeps its own TestResult. This is the one verdict for
// the rack on top of them, with the trays that disagree named, because a rack
// is accepted or rejected as a unit and "17 of 18 trays passed" must not be
// readable as a rack that passed.
//
// It is derived from the trays' results and never decides anything on its
// own: a tray that failed has already failed the run. Membership (which trays
// are in which rack) is pinned when the run starts.
type RackVerdict struct {
	// Test is the planned test's name (with any variant suffix).
	Test string `json:"test"`
	// Rack is the value of the rack topology label.
	Rack string `json:"rack"`
	// Phase is Passed only if every tray Passed. Any Failed tray makes it
	// Failed. Otherwise any tray that Errored, was Cancelled, Skipped or never
	// ran leaves the rack unjudged (Error, or Cancelled when that is all it
	// was). Running while trays are still owed a result.
	Phase RunPhase `json:"phase"`
	// Trays is every tray in the rack, in target order.
	Trays []RackTray `json:"trays"`
	// Message says how many trays passed and names each dissenting tray.
	// +optional
	Message string `json:"message,omitempty"`
}

// RackTray is one tray's part in a RackVerdict.
type RackTray struct {
	// Node is the node the tray is.
	Node string `json:"node"`
	// Tray is the node's burnin.glimmer.ai/tray label, if it has one.
	// +optional
	Tray string `json:"tray,omitempty"`
	// Phase is the tray's own result phase; empty while it has none.
	// +optional
	Phase RunPhase `json:"phase,omitempty"`
}
