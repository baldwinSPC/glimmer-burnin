package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CycleMethod is how a node-cycle test cycles the node (#764).
// +kubebuilder:validation:Enum=PowerCycle;Reboot;LinkFlap
type CycleMethod string

const (
	// CycleMethodPowerCycle resets the system through its BMC with Redfish
	// ComputerSystem.Reset. It needs spec.redfish (endpoint and a Secret
	// carrying the bmc-credential opt-in); the request is sent from an
	// off-node pod whose egress is pinned to the BMC.
	CycleMethodPowerCycle CycleMethod = "PowerCycle"
	// CycleMethodReboot asks the node's init (systemd) for an orderly reboot
	// from a privileged one-shot pod on the node, with the host PID namespace.
	CycleMethodReboot CycleMethod = "Reboot"
	// CycleMethodLinkFlap sets one named network interface down and up,
	// spec.cycle.cycles times, in one pod on the host network, and measures how
	// long the link takes to retrain and what error counters moved. The node
	// is not rebooted. The interface carrying the node's default route or any
	// of its Kubernetes addresses is refused.
	CycleMethodLinkFlap CycleMethod = "LinkFlap"
)

// MaxCycles is the hard ceiling on spec.cycle.cycles, enforced by the CRD and
// again by the reconciler (which must not assume the apiserver validated a
// pinned plan).
const MaxCycles = 50

// CycleSpec configures a node-cycle test. Every method is disruptive, so
// three bounds apply whatever is written here: the operator must have been
// started with the method allowed (--allow-node-cycling), the node must be
// cordoned when each action is taken, and cycles is capped at MaxCycles.
type CycleSpec struct {
	// Method is PowerCycle, Reboot or LinkFlap.
	Method CycleMethod `json:"method"`

	// Cycles is how many power cycles, reboots or link flaps to perform.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	Cycles int32 `json:"cycles"`

	// ProbeTest names a fingerprint-probe test in the same profile. Required
	// for PowerCycle and Reboot: its pod is run once before the first cycle
	// for a baseline and again after every cycle, and a device present in the
	// baseline and missing after a cycle fails the test. The probe test also
	// runs on its own in profile order.
	// +optional
	ProbeTest string `json:"probeTest,omitempty"`

	// ResetType is the Redfish ResetType a PowerCycle sends: PowerCycle (the
	// default), FullPowerCycle (an AC cycle, where the service supports it) or
	// ForceRestart. The runner refuses a value the BMC does not advertise in
	// its allowable values rather than substituting another.
	// +kubebuilder:validation:Enum=PowerCycle;FullPowerCycle;ForceRestart
	// +optional
	ResetType string `json:"resetType,omitempty"`

	// ReadyTimeoutSeconds is how long a node may take, after a cycle's action,
	// to come back under a new boot ID and report Ready. A node that rebooted
	// and does not return within it fails the test. Defaults to 1800.
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=7200
	// +optional
	ReadyTimeoutSeconds *int32 `json:"readyTimeoutSeconds,omitempty"`

	// Interface is the network interface a LinkFlap takes down and up.
	// Required for LinkFlap and refused for the other methods.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.:-]{1,15}$`
	// +optional
	Interface string `json:"interface,omitempty"`

	// HoldDownSeconds is how long a LinkFlap keeps the link down each cycle.
	// Defaults to 5.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	// +optional
	HoldDownSeconds *int32 `json:"holdDownSeconds,omitempty"`

	// LinkTimeoutSeconds is how long a LinkFlap waits for carrier after
	// setting the link up. A link that does not retrain within it is a failed
	// flap. Defaults to 60.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=600
	// +optional
	LinkTimeoutSeconds *int32 `json:"linkTimeoutSeconds,omitempty"`
}

// CycleStage is where one node's cycle loop stands.
type CycleStage string

const (
	// CycleStageBaseline: the probe pod before the first cycle.
	CycleStageBaseline CycleStage = "Baseline"
	// CycleStageAction: the power-cycle or reboot pod for the current cycle.
	CycleStageAction CycleStage = "Action"
	// CycleStageAwaitingReady: waiting for a new boot ID and Ready.
	CycleStageAwaitingReady CycleStage = "AwaitingReady"
	// CycleStageProbe: the probe pod after the current cycle.
	CycleStageProbe CycleStage = "Probe"
)

// CycleProgress is one node's position in a PowerCycle or Reboot loop. It is
// persisted on the TestResult because the loop outlives every pod in it and
// any operator restart.
type CycleProgress struct {
	// Attempt is the attempt this progress belongs to. A retry after an Error
	// starts the loop again from the baseline.
	Attempt int32 `json:"attempt"`
	// Stage is the step in flight.
	Stage CycleStage `json:"stage"`
	// Cycle is the 1-based cycle in flight (0 during the baseline).
	Cycle int32 `json:"cycle"`
	// CyclesCompleted counts cycles whose node returned and was re-probed.
	CyclesCompleted int32 `json:"cyclesCompleted"`
	// CycleFailures counts completed cycles after which inventory was missing
	// or had regressed (a narrower link, new AER errors, a port down or
	// slower, a manifest component that no longer conforms).
	CycleFailures int32 `json:"cycleFailures"`
	// BootID is the node's boot ID when the current cycle's action was taken;
	// the cycle has happened only once the node reports a different one.
	// +optional
	BootID string `json:"bootID,omitempty"`
	// ActionAt is when the current cycle's action pod was seen running.
	// +optional
	ActionAt *metav1.Time `json:"actionAt,omitempty"`
	// ReadyMaxSeconds is the longest any cycle took to return Ready.
	// +optional
	ReadyMaxSeconds int32 `json:"readyMaxSeconds,omitempty"`
	// Baseline is the inventory the probe reported before the first cycle.
	// +optional
	Baseline map[string]string `json:"baseline,omitempty"`
	// Findings records what each failed cycle lost, newest last, bounded.
	// +optional
	Findings []string `json:"findings,omitempty"`
}
