package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SoakContinuity is how continuously a segmented soak held its load.
//
// A soak is a claim that the part was held under load for the whole duration.
// SegmentsCompleted says how many windows were measured; it cannot say whether
// they ran back to back or with a two-hour outage in the middle, and a part
// allowed to cool between windows never reaches the thermal steady state the
// soak exists to hold it at. This block is that missing half: every
// interruption, and every gap in load, recorded rather than silently absorbed.
//
// It is BOOKKEEPING, never a verdict. Nothing here moves a phase; it is what a
// reader (or a later gate) needs to judge whether a passing soak was a soak.
type SoakContinuity struct {
	// Interruptions counts the segments lost to the cluster rather than to
	// the hardware: the pod was deleted or evicted (PodVanished,
	// PodInterrupted) or stopped heartbeating (HeartbeatLost). Each one
	// re-ran the same segment index. The first spec.soak.maxInterruptions of
	// them were charged to that budget and the rest to retryOnErrorLimit.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Interruptions int32 `json:"interruptions,omitempty"`

	// LastInterruption is the message of the most recent interruption.
	// +optional
	LastInterruption string `json:"lastInterruption,omitempty"`

	// LoadSeconds is the total time a pod of this soak was running on the
	// hardware, summed over every attempt that started — clean, errored or
	// interrupted alike, because the device was loaded either way.
	// +kubebuilder:validation:Minimum=0
	// +optional
	LoadSeconds int64 `json:"loadSeconds,omitempty"`

	// MaxLoadGapSeconds is the longest time between one attempt's pod
	// finishing and the next one's starting: the longest the part sat without
	// load in the middle of its soak.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxLoadGapSeconds int64 `json:"maxLoadGapSeconds,omitempty"`

	// LoadDutyPct is LoadSeconds as a percentage of the wall-clock time since
	// the soak's first pod started, to one decimal place. A soak that never
	// lost a minute reads close to 100.
	// +optional
	LoadDutyPct string `json:"loadDutyPct,omitempty"`

	// LastLoadEndedAt is when the most recent attempt that started stopped
	// running. It is what the next attempt's gap is measured from, persisted
	// so a controller restart cannot lose it.
	// +optional
	LastLoadEndedAt *metav1.Time `json:"lastLoadEndedAt,omitempty"`

	// ResumedFrom names the earlier run (spec.resumeFrom) whose segments,
	// aggregate and continuity this soak continued, when it did. Empty for a
	// soak that started from segment 1.
	// +optional
	ResumedFrom string `json:"resumedFrom,omitempty"`

	// SoakStartedAt is when the soak's first segment started, carried across a
	// resume so LoadDutyPct is measured over the whole soak rather than over
	// this run alone. Nil means the result's own startedAt.
	// +optional
	SoakStartedAt *metav1.Time `json:"soakStartedAt,omitempty"`
}
