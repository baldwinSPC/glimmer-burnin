package v1alpha1

// ConcurrentVerdict is the combined verdict of one concurrent group on one
// node: the node held every member's load at once, and this says whether it
// came through all of it.
//
// It is fail-closed: Passed only when EVERY member passed on the node. Any
// Failed member makes it Failed. Otherwise a member that errored, skipped,
// was cancelled or never ran leaves the combined load unmeasured, which is
// Error (Cancelled when that is all it was) and never a pass. Running while
// members are still owed a result.
type ConcurrentVerdict struct {
	// Group is the concurrent group's name.
	Group string `json:"group"`
	// Node is the node the members ran on together.
	Node string `json:"node"`
	// Phase is the combined verdict, by the rule above.
	Phase RunPhase `json:"phase"`
	// Members is every member's own phase on this node, in plan order.
	Members []ConcurrentMember `json:"members"`
	// Message says how many members passed and names each dissenting one.
	// +optional
	Message string `json:"message,omitempty"`
}

// ConcurrentMember is one member's part in a ConcurrentVerdict.
type ConcurrentMember struct {
	// Test is the member's planned test name.
	Test string `json:"test"`
	// Phase is the member's own result phase; empty while it has none.
	// +optional
	Phase RunPhase `json:"phase,omitempty"`
}
