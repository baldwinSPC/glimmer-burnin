package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The root kinds. Their markers — scope, short names, subresources, printer
// columns, root-level CEL — must match v1alpha1's: schema_test.go compares the
// two versions of every generated CRD and fails on any difference.

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bit,categories=burnin
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="Scope",type=string,JSONPath=`.spec.scope`

// BurnInTest is a single, reusable hardware acceptance test.
type BurnInTest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInTestSpec   `json:"spec,omitempty"`
	Status            BurnInTestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInTestList contains a list of BurnInTest.
type BurnInTestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInTest `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bip,categories=burnin
// +kubebuilder:printcolumn:name="FailFast",type=boolean,JSONPath=`.spec.failFast`
// +kubebuilder:printcolumn:name="MinEvidence",type=integer,JSONPath=`.spec.minimumEvidence`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BurnInProfile is an ordered acceptance suite of BurnInTests.
type BurnInProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInProfileSpec   `json:"spec,omitempty"`
	Status            BurnInProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInProfileList contains a list of BurnInProfile.
type BurnInProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInProfile `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bir,categories=burnin
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.startedAt) || (self.spec.profileRef == oldSelf.spec.profileRef && self.spec.target == oldSelf.spec.target)",message="spec.profileRef and spec.target are immutable once the run has started"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.startedAt) || ((has(self.spec.baseline) && self.spec.baseline) == (has(oldSelf.spec.baseline) && oldSelf.spec.baseline) && (has(self.spec.force) && self.spec.force) == (has(oldSelf.spec.force) && oldSelf.spec.force))",message="spec.baseline and spec.force are immutable once the run has started"
// +kubebuilder:printcolumn:name="Profile",type=string,JSONPath=`.spec.profileRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Baseline",type=boolean,JSONPath=`.spec.baseline`,priority=1
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.nodeCount`
// +kubebuilder:printcolumn:name="Queue",type=integer,JSONPath=`.status.queuePosition`,priority=1
// +kubebuilder:printcolumn:name="Passed",type=integer,JSONPath=`.status.passed`
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=`.status.failed`
// +kubebuilder:printcolumn:name="Errored",type=integer,JSONPath=`.status.errored`
// +kubebuilder:printcolumn:name="Skipped",type=integer,JSONPath=`.status.skipped`
// +kubebuilder:printcolumn:name="Estimate",type=integer,JSONPath=`.status.estimate.totalSeconds`,description="Best-case wall-clock in seconds"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BurnInRun is one execution of a BurnInProfile against a target.
//
// Settled per-execution detail lives in the run's BurnInResult objects;
// status.results is the controller's in-flight working state plus a bounded,
// deprecated copy of settled detail (see the field's documentation).
type BurnInRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInRunSpec   `json:"spec,omitempty"`
	Status            BurnInRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInRunList contains a list of BurnInRun.
type BurnInRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInRun `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bisc,categories=burnin
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Profile",type=string,JSONPath=`.spec.profileRef`
// +kubebuilder:printcolumn:name="Suspend",type=boolean,JSONPath=`.spec.suspend`
// +kubebuilder:printcolumn:name="Last Schedule",type=date,JSONPath=`.status.lastScheduleTime`
// +kubebuilder:printcolumn:name="Last Phase",type=string,JSONPath=`.status.lastRunPhase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BurnInSchedule runs a BurnInProfile against a target periodically.
type BurnInSchedule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInScheduleSpec   `json:"spec,omitempty"`
	Status            BurnInScheduleStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInScheduleList contains a list of BurnInSchedule.
type BurnInScheduleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInSchedule `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bis,categories=burnin
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`

// BurnInSink is a result-export target — the generic contract that lets an
// external control plane consume burn-in verdicts with no code dependency.
type BurnInSink struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInSinkSpec   `json:"spec,omitempty"`
	Status            BurnInSinkStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInSinkList contains a list of BurnInSink.
type BurnInSinkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInSink `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=nfp,categories=burnin
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="Digest",type=string,JSONPath=`.status.digest`

// NodeFingerprint is the captured hardware/network identity of a node.
type NodeFingerprint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NodeFingerprintSpec   `json:"spec,omitempty"`
	Status            NodeFingerprintStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NodeFingerprintList contains a list of NodeFingerprint.
type NodeFingerprintList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeFingerprint `json:"items"`
}

// BurnInResult holds the settled detail of one run's executions on one node.
// It is written only by the controller and owned by its run.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=bires,categories=burnin
// +kubebuilder:printcolumn:name="Run",type=string,JSONPath=`.spec.runName`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.node`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BurnInResult struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInResultSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// BurnInResultList contains a list of BurnInResult.
type BurnInResultList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInResult `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=bib,categories=burnin
// +kubebuilder:printcolumn:name="Key",type=string,JSONPath=`.spec.key`
// +kubebuilder:printcolumn:name="Revision",type=integer,JSONPath=`.spec.revision`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BurnInBaseline is what one hardware model normally measures, built from
// sealed results with provenance (#699). A threshold reads it through
// fromBaseline when a run's plan is pinned; it is never read again by that run.
type BurnInBaseline struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInBaselineSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInBaselineList contains a list of BurnInBaseline.
type BurnInBaselineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInBaseline `json:"items"`
}

// BurnInFacilityCeiling is a cluster-wide bound on concurrent burn-in load per
// power domain. It is optional: with none, runs are bounded only by their own
// maxConcurrentNodes.
//
// +kubebuilder:object:root=true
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

// +kubebuilder:object:root=true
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
