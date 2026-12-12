package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BurnInPolicyName is the one BurnInPolicy the operator reads. The policy is a
// singleton so that "what may this namespace do?" has exactly one answer: two
// policies would need a merge rule, and a merge rule is where a tenant finds
// the gap. Any other name is refused by the CRD.
const BurnInPolicyName = "default"

// BurnInPolicySpec is the operator's own word on who may test what, and how
// much of the room every run together may use.
//
// Every BurnInRun field that bounds load — target, maxConcurrentNodes, force,
// deadlineSeconds — is written by whoever creates the run. That is the right
// default for a single team and the wrong one for a shared fleet: any
// namespace could target any node, hold it cordoned for as long as a run
// lives, set its own concurrency, and override the cross-run guard. This
// object is cluster-scoped, so only whoever administers the cluster writes it,
// and the operator enforces it at admission, before a run holds anything.
//
// ABSENT MEANS UNRESTRICTED, and that is the only fail-open case: a cluster
// that has never created a policy behaves exactly as it did before policies
// existed. Once the policy exists, a namespace it does not list is refused.
type BurnInPolicySpec struct {
	// Namespaces lists, per namespace, which nodes its runs may target and the
	// ceilings on what those runs may ask for. A namespace not listed here may
	// not run burn-ins at all while this policy exists. A BurnInSchedule's runs
	// are created in the schedule's namespace and are held to the same entry.
	// +listType=map
	// +listMapKey=namespace
	// +optional
	Namespaces []NamespacePolicy `json:"namespaces,omitempty"`

	// Facility bounds the load of ALL admitted runs together, across every
	// namespace. Unset means no operator-wide bound beyond the per-run ones.
	// +optional
	Facility *FacilityPolicy `json:"facility,omitempty"`
}

// NamespacePolicy is what one namespace's runs may do.
type NamespacePolicy struct {
	// Namespace is the exact name of the namespace this entry governs.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`

	// NodeSelector is the set of nodes this namespace's runs may target. A run
	// with any target outside it is refused before anything is cordoned, and
	// the refusal names the namespace and the node. An empty selector ({})
	// selects every node, and must be written deliberately.
	// +kubebuilder:validation:Required
	NodeSelector metav1.LabelSelector `json:"nodeSelector"`

	// MaxConcurrentNodes is the highest spec.maxConcurrentNodes a run in this
	// namespace may set. A run asking for more is refused rather than quietly
	// lowered: the run's author decided how many nodes to load at once, and a
	// different number would measure under different conditions.
	//
	// The value the run was admitted with is recorded in
	// status.admittedCeilings and the run is held to it for its whole life, so
	// raising spec.maxConcurrentNodes after admission does not widen it.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxConcurrentNodes *int32 `json:"maxConcurrentNodes,omitempty"`

	// MaxRunSeconds is the longest a run in this namespace may hold its
	// targets. A run with no spec.deadlineSeconds is given this as its
	// deadline; a run asking for a longer one is refused. Recorded in
	// status.admittedCeilings like MaxConcurrentNodes.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxRunSeconds *int32 `json:"maxRunSeconds,omitempty"`

	// AllowForce permits spec.force in this namespace. DEFAULT false: a run
	// that sets spec.force in a namespace without it is refused, whether or
	// not its targets were busy, because force overrides another tenant's
	// claim on a node.
	// +optional
	AllowForce bool `json:"allowForce,omitempty"`
}

// FacilityPolicy bounds the combined load of every admitted run.
//
// Each run's load is counted at admission as the most nodes it can drive at
// once — min(its admitted maxConcurrentNodes, its target count) — which is an
// upper bound and therefore safe: a run that is between waves is counted as
// though it were not. A run is admitted only if its own load plus every run
// ahead of it in admission order fits under every ceiling. Otherwise a run
// with spec.admission Queue waits, Pending, and is admitted first-come
// first-served as load comes down (runs still waiting count as ahead, so a
// later run cannot take headroom an earlier one is waiting for); any other run
// is refused. A run that could never fit on its own, or whose own targets have
// no known draw under maxPowerWatts, is refused either way.
//
// +kubebuilder:validation:XValidation:rule="!has(self.maxPowerWatts) || has(self.nodePowerWatts) || (has(self.nodePower) && size(self.nodePower) > 0)",message="maxPowerWatts needs nodePowerWatts or nodePower to know what a node draws"
type FacilityPolicy struct {
	// MaxCordonedNodes is the most nodes all runs together may drive at once.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxCordonedNodes *int32 `json:"maxCordonedNodes,omitempty"`

	// MaxPowerWatts is the most power all runs together may draw at once, as
	// the sum over the nodes counted in MaxCordonedNodes of what each draws at
	// full load (NodePower, else NodePowerWatts).
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxPowerWatts *int64 `json:"maxPowerWatts,omitempty"`

	// NodePowerWatts is the full-load draw assumed for a node no NodePower
	// entry matches. Without it, a run targeting such a node is refused while
	// MaxPowerWatts is set: a node whose draw is unknown cannot be counted
	// against a budget.
	// +kubebuilder:validation:Minimum=1
	// +optional
	NodePowerWatts *int64 `json:"nodePowerWatts,omitempty"`

	// NodePower gives the full-load draw of the nodes each selector matches.
	// The FIRST matching entry wins.
	// +optional
	NodePower []NodePowerRule `json:"nodePower,omitempty"`
}

// NodePowerRule is the full-load draw of the nodes a selector matches.
type NodePowerRule struct {
	// +kubebuilder:validation:Required
	NodeSelector metav1.LabelSelector `json:"nodeSelector"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	Watts int64 `json:"watts"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Cluster,categories=burnin
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default'",message="the operator reads only the BurnInPolicy named default"

// BurnInPolicy is the cluster-wide policy on which namespaces may burn in which
// nodes, and the facility ceilings on all runs together. A singleton named
// "default".
type BurnInPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInPolicySpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInPolicyList contains a list of BurnInPolicy.
type BurnInPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInPolicy `json:"items"`
}
