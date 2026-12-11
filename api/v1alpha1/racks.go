package v1alpha1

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

// AnnotationNodePowerWatts is written on a NODE by whoever knows its power
// draw under burn-in — a fleet inventory sync, or an administrator — as a
// decimal number of watts. It is read, never written, by this operator, and it
// overrides spec.racks.nodePowerWatts for that node.
const AnnotationNodePowerWatts = "burnin.glimmer.ai/power-watts"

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
	// as those runs finish. The default for a run a BurnInSchedule creates.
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
)
