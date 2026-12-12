package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ExecutionOrder decides how a run walks its profile across its targets.
// +kubebuilder:validation:Enum=TestMajor;NodeMajor
type ExecutionOrder string

const (
	// OrderTestMajor is the default and the behaviour every run had before the
	// field existed: test N+1 starts nowhere until test N has finished on every
	// target, and a node with no open result between two tests is given back to
	// the scheduler in the gap.
	OrderTestMajor ExecutionOrder = "TestMajor"

	// OrderNodeMajor runs each node's WHOLE profile before the node is released
	// and its concurrency slot is offered to the next target. Up to
	// maxConcurrentNodes nodes are in flight at once, each walking the profile
	// at its own pace (pre-check, soak, post-check, release), and the node stays
	// cordoned between its tests. Every test in a NodeMajor run must be Node
	// scope: a Pair or Group test needs nodes that are not yet admitted, so it
	// would wait on a slot the nodes ahead of it never give back. Such a run is
	// refused at start with the reason.
	OrderNodeMajor ExecutionOrder = "NodeMajor"
)

// StageResult is the folded verdict of one stage on one node.
//
// A stage is the set of profile tests that share a `stage` name. They are
// launched together on a node and held under load at the same time, for one
// combined window, so that the accelerators, host memory, storage and fabric
// are stressed together rather than one at a time. Each member keeps its OWN
// TestResult, judged against its own thresholds exactly as it would be alone;
// this record says what the stage as a whole amounted to on the node.
type StageResult struct {
	// Name is the stage name the profile gave its members.
	Name string `json:"name"`
	// Node is the node the stage ran on.
	Node string `json:"node"`
	// Phase folds the members' verdicts with the precedence a Pair or Group
	// verdict uses, Error > Failed > Skipped > Passed, with one addition: a
	// stage whose members all passed but whose final attempts never ran at the
	// same time is Error. Its mixed-load claim was not measured, and a Pass
	// for it would certify a combination of loads the node was never under.
	Phase RunPhase `json:"phase"`
	// Tests are the members' result names, in plan order.
	Tests []string `json:"tests"`
	// WindowSeconds is the combined window the members were planned to share:
	// the longest member duration, pinned onto every member that honours a
	// duration.
	// +optional
	WindowSeconds int32 `json:"windowSeconds,omitempty"`
	// OverlapStartedAt and OverlapEndedAt bound the interval during which every
	// member that applied load (every member not Skipped) was running its final
	// attempt. Absent when there was no such interval.
	// +optional
	OverlapStartedAt *metav1.Time `json:"overlapStartedAt,omitempty"`
	// +optional
	OverlapEndedAt *metav1.Time `json:"overlapEndedAt,omitempty"`
	// OverlapSeconds is the length of that interval: how long the node was
	// actually under the stage's combined load.
	// +optional
	OverlapSeconds int64 `json:"overlapSeconds,omitempty"`
	// FinishedAt is when the last member settled.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// Message explains a non-Passed phase.
	// +optional
	Message string `json:"message,omitempty"`
}
