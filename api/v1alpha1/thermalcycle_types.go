package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ThermalCycleSpec turns a segmented soak into a thermal cycling soak (#943).
// Each segment is one load phase; after it the node is held idle (or power
// cycled) and a health test must pass before the next. docs/soaks.md.
type ThermalCycleSpec struct {
	// IdleSeconds is the cool-down after every load window: the node stays
	// cordoned and held, with nothing of this run on it.
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=86400
	IdleSeconds int32 `json:"idleSeconds"`

	// HealthTest names another Node-scope test in the same profile. It runs
	// once before the first window as the baseline and after every cool-down,
	// and must pass each time. It also runs on its own in profile order.
	// +kubebuilder:validation:MinLength=1
	HealthTest string `json:"healthTest"`

	// MaxEccGrowth is how far the health test's lifetime ECC counters
	// (eccUncorrectedLifetime plus remappedRows) may grow over the baseline
	// before the soak fails. Default 0.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxEccGrowth *int32 `json:"maxEccGrowth,omitempty"`

	// PowerCycleTest names a node-cycle test (PowerCycle or Reboot) in the
	// same profile. When set, every cool-down also cycles the node by that
	// test's method, under the same --allow-node-cycling and cordon gates.
	// +optional
	PowerCycleTest string `json:"powerCycleTest,omitempty"`
}

// ThermalCycleStage is where one node's thermal cycling loop stands.
type ThermalCycleStage string

const (
	// ThermalStageBaseline: the health test before the first load window.
	ThermalStageBaseline ThermalCycleStage = "Baseline"
	// ThermalStageLoad: the current load window (an ordinary soak segment).
	ThermalStageLoad ThermalCycleStage = "Load"
	// ThermalStageIdle: the cool-down dwell after a load window.
	ThermalStageIdle ThermalCycleStage = "Idle"
	// ThermalStageAction: the power-cycle or reboot pod of the cool-down.
	ThermalStageAction ThermalCycleStage = "Action"
	// ThermalStageAwaitingReady: waiting for a new boot ID and Ready.
	ThermalStageAwaitingReady ThermalCycleStage = "AwaitingReady"
	// ThermalStageHealth: the health test after the cool-down.
	ThermalStageHealth ThermalCycleStage = "Health"
)

// ThermalCycleRecord is what one completed cycle measured.
type ThermalCycleRecord struct {
	// Cycle is 1-based.
	Cycle int32 `json:"cycle"`
	// PeakC is the hottest reading of the cycle's load window.
	// +optional
	PeakC string `json:"peakC,omitempty"`
	// IdleC is the health test's reading after the cool-down.
	// +optional
	IdleC string `json:"idleC,omitempty"`
	// SwingC is PeakC minus IdleC, absent when either was not reported.
	// +optional
	SwingC string `json:"swingC,omitempty"`
	// EccGrowth is the lifetime ECC growth over the baseline after this cycle.
	// +optional
	EccGrowth int64 `json:"eccGrowth,omitempty"`
}

// ThermalCycleProgress is one node's position in a thermal cycling loop,
// persisted on the TestResult because the loop outlives every pod in it, any
// operator restart and, with PowerCycleTest, the node's own reboots.
type ThermalCycleProgress struct {
	// Stage is the step in flight.
	Stage ThermalCycleStage `json:"stage"`
	// Cycle is the 1-based cycle in flight (0 during the baseline).
	Cycle int32 `json:"cycle"`
	// CyclesCompleted counts cycles whose post-cycle health check passed.
	// +optional
	CyclesCompleted int32 `json:"cyclesCompleted,omitempty"`
	// EccGrowth is the lifetime ECC growth over the baseline at the last check.
	// +optional
	EccGrowth int64 `json:"eccGrowth,omitempty"`
	// IdleSince is when the current cool-down began.
	// +optional
	IdleSince *metav1.Time `json:"idleSince,omitempty"`
	// BootID is the node's boot ID when the cool-down's power cycle was taken.
	// +optional
	BootID string `json:"bootID,omitempty"`
	// ActionAt is when the power-cycle pod was seen to finish or start.
	// +optional
	ActionAt *metav1.Time `json:"actionAt,omitempty"`
	// Baseline is the health test's device and ECC readings before cycle 1.
	// +optional
	Baseline map[string]string `json:"baseline,omitempty"`
	// SwingMinC is the smallest SwingC over every cycle so far.
	// +optional
	SwingMinC string `json:"swingMinC,omitempty"`
	// Cycles records each cycle, the most recent last, bounded.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Cycles []ThermalCycleRecord `json:"cycles,omitempty"`
}
