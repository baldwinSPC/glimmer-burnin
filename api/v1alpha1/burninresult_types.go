package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BurnInResult is the per-execution DETAIL of one BurnInRun on one node: every
// settled result whose first node is this one, in full, and the readings this
// node reported for any Pair or Group execution it took part in (issue #630).
//
// It exists because BurnInRun.status cannot hold that detail on a large run. A
// status with one full TestResult per test per node passes the apiserver's
// object limit at a few hundred nodes, and a status write the apiserver refuses
// is a run that cannot record its verdict.
//
// # What it is NOT
//
// It is not where a verdict is decided, and nothing here is ever read as a
// reason to pass. The run's own status keeps everything that justifies a
// destructive or terminal decision: the per-execution phase of every settled
// result (status.settled), the in-flight executions in full, the counters, and
// the phase. That is invariant 10 (docs/dev/invariants.md): the record that
// justifies destroying a pod is readable from the run itself, and it stays in
// one object, so there is never a write spanning two objects that a verdict
// depends on.
//
// # Ordering
//
// A record is written BEFORE the run status that marks its execution settled.
// A run status therefore never references detail that does not exist yet. If a
// record is later missing or does not match the run's status — deleted by hand,
// or left behind by an earlier run of the same name — the controller treats the
// execution as UNKNOWN: a Passed execution whose detail cannot be shown
// settles Error, never Passed.
//
// The run owns every record it writes (a controller owner reference), so they
// are garbage-collected with it.
//
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=bires,categories=burnin
// +kubebuilder:printcolumn:name="Run",type=string,JSONPath=`.spec.runName`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.node`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BurnInResult struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInResultSpec `json:"spec"`
}

// BurnInResultSpec is the record itself. It is written only by the controller.
type BurnInResultSpec struct {
	// RunName is the BurnInRun this record belongs to, in the same namespace.
	// +kubebuilder:validation:MinLength=1
	RunName string `json:"runName"`

	// RunUID is that run's UID. A record whose RunUID is not the run's is from
	// an earlier run of the same name, and is never read as this run's
	// evidence.
	// +kubebuilder:validation:MinLength=1
	RunUID string `json:"runUID"`

	// Node is the node this record is about.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`

	// Results are the settled executions whose FIRST node is Node — the node
	// itself at Node scope, the server at Pair scope, rank 0 at Group scope —
	// in full: metrics, gates, attempts, artifacts. Each appears once, keyed by
	// test name and node set, and is replaced if the execution is recorded
	// again.
	// +optional
	Results []TestResult `json:"results,omitempty"`

	// NodeMetrics are this node's OWN readings for every multi-node (Pair or
	// Group) execution it took part in — issue #121.
	//
	// A Pair or Group execution has one TestResult naming every node, and its
	// Metrics are the values the thresholds were evaluated against, combined
	// across the nodes by each metric's registered Combination. That is the
	// right input to a gate and the wrong place to look for what one node
	// measured: a reading taken on one node is about that node, and
	// attributing it to all of them is how one rank's temperature certifies
	// another's. Each node's own reading is kept here, on that node's record.
	// +optional
	NodeMetrics []NodeMetricSet `json:"nodeMetrics,omitempty"`
}

// NodeMetricSet is one node's own readings from one multi-node execution.
type NodeMetricSet struct {
	// Test is the test name, as on the execution's TestResult.
	// +kubebuilder:validation:MinLength=1
	Test string `json:"test"`

	// Nodes is the execution's full node set, so the reading can be matched to
	// the one TestResult it belongs to.
	Nodes []string `json:"nodes"`

	// Metrics are this node's readings, keyed by REGISTERED metric name
	// (pkg/contract's registry). A name the registry does not know is not
	// recorded here — it stays in the combined TestResult.Metrics — because a
	// per-node view is only useful when every reader agrees what each key is.
	// The reserved value "n/a" means the runner on this node declared the
	// metric unmeasurable.
	// +optional
	Metrics map[string]string `json:"metrics,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInResultList contains a list of BurnInResult.
type BurnInResultList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInResult `json:"items"`
}
