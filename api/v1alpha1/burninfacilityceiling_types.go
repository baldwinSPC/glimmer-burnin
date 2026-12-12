package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BurnInFacilityCeilingSpec bounds how much burn-in load the operator puts on a
// power domain at once, ACROSS every BurnInRun in the cluster.
//
// maxConcurrentNodes is per run, so two runs each within their own cap can
// still load a rack past what its feed was provisioned for. A ceiling is
// consulted before any runner pod is created, by every run: a launch that would
// take a domain past it WAITS — the run stays Running, holds nothing new, and
// says why in its FacilityCeiling condition — rather than exceeding it.
//
// A node counts as loaded while any BurnInRun has a live runner pod on it or
// still owes it a result (the gap between two segments of a soak is a pause,
// not capacity another run may take). The count is conservative: a node is
// loaded from the moment its pod is created until it terminates, whatever
// phase of a duty cycle or ramp it is in.
//
// +kubebuilder:validation:XValidation:rule="has(self.maxLoadedNodes) || has(self.maxWatts) || has(self.rampNodesPer)",message="set maxLoadedNodes, maxWatts, a ramp, or any combination"
// +kubebuilder:validation:XValidation:rule="has(self.rampNodesPer) == has(self.rampIntervalSeconds)",message="a ramp needs both rampNodesPer and rampIntervalSeconds"
// +kubebuilder:validation:XValidation:rule="!has(self.maxWatts) || has(self.nodeWatts)",message="maxWatts needs nodeWatts: the draw assumed for a node with no burnin.glimmer.ai/power-watts annotation"
type BurnInFacilityCeilingSpec struct {
	// NodeSelector picks the nodes this ceiling governs by label equality, as
	// a pod's nodeSelector does. Empty governs every node.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// TopologyKey is the node label whose value names a power domain — a rack,
	// a row, a PDU, a zone. The limits apply to each domain separately. Empty
	// makes every selected node one domain. A selected node without the label
	// is never admitted: which feed it is on is exactly what the ceiling needs
	// to know.
	// +optional
	TopologyKey string `json:"topologyKey,omitempty"`

	// MaxLoadedNodes is how many nodes of one domain may be under burn-in load
	// at the same time.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxLoadedNodes *int32 `json:"maxLoadedNodes,omitempty"`

	// MaxWatts is the most burn-in draw, in whole watts, one domain may carry
	// at once: the sum of each loaded node's watts.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxWatts *int64 `json:"maxWatts,omitempty"`

	// NodeWatts is the draw, in whole watts, counted for a loaded node that
	// carries no burnin.glimmer.ai/power-watts annotation of its own. Required
	// with maxWatts.
	// +kubebuilder:validation:Minimum=0
	// +optional
	NodeWatts *int64 `json:"nodeWatts,omitempty"`

	// RampNodesPer, with RampIntervalSeconds, stages a domain's load: at most
	// this many of its nodes may go from idle to burn-in load within any
	// rampIntervalSeconds, counting every run. It is the per-rack ramp
	// (spec.racks, the operator's --rack-ramp-* flags) counted over the
	// ceiling's domain instead, so racks ramping at the same time in one row
	// or behind one PDU cannot step that domain up faster than this between
	// them. A node's step is read from its burnin.glimmer.ai/loaded-since
	// stamp; a loaded node without one counts as loaded long ago.
	// +kubebuilder:validation:Minimum=1
	// +optional
	RampNodesPer *int32 `json:"rampNodesPer,omitempty"`

	// RampIntervalSeconds is the window rampNodesPer counts over.
	// +kubebuilder:validation:Minimum=1
	// +optional
	RampIntervalSeconds *int32 `json:"rampIntervalSeconds,omitempty"`
}

// BurnInFacilityCeiling is a cluster-wide bound on concurrent burn-in load per
// power domain. It is optional: with none, runs are bounded only by their own
// maxConcurrentNodes.
//
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Cluster,shortName=bifc,categories=burnin
// +kubebuilder:printcolumn:name="Topology",type=string,JSONPath=`.spec.topologyKey`
// +kubebuilder:printcolumn:name="Max Nodes",type=integer,JSONPath=`.spec.maxLoadedNodes`
// +kubebuilder:printcolumn:name="Max W",type=integer,JSONPath=`.spec.maxWatts`
type BurnInFacilityCeiling struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec BurnInFacilityCeilingSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInFacilityCeilingList contains a list of BurnInFacilityCeiling.
type BurnInFacilityCeilingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInFacilityCeiling `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BurnInFacilityCeiling{}, &BurnInFacilityCeilingList{})
}
