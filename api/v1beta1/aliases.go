package v1beta1

import "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"

// Every type below the root kinds, and every constant, is the v1alpha1 one.
//
// This is what makes "v1beta1 has v1alpha1's schema" true by construction
// rather than by care: controller-gen generates both versions' schemas from the
// SAME Go types and markers, so they cannot drift field by field. Only the root
// kinds (types.go) are declared here, because a kind must be a distinct Go type
// per version to register in a scheme.
//
// aliases_test.go fails if v1alpha1 gains an exported type or constant that is
// not aliased here, so a v1beta1 client never has to import v1alpha1 for a name.

type (
	AdmittedCeilings          = v1alpha1.AdmittedCeilings
	FacilityPolicy            = v1alpha1.FacilityPolicy
	NamespacePolicy           = v1alpha1.NamespacePolicy
	NodePowerRule             = v1alpha1.NodePowerRule
	BurnInPolicySpec          = v1alpha1.BurnInPolicySpec
	Applicability             = v1alpha1.Applicability
	AppliedGate               = v1alpha1.AppliedGate
	ArtifactRef               = v1alpha1.ArtifactRef
	AttemptTrigger            = v1alpha1.AttemptTrigger
	BurnInProfileSpec         = v1alpha1.BurnInProfileSpec
	BurnInProfileStatus       = v1alpha1.BurnInProfileStatus
	BurnInResultSpec          = v1alpha1.BurnInResultSpec
	BurnInRunSpec             = v1alpha1.BurnInRunSpec
	BurnInRunStatus           = v1alpha1.BurnInRunStatus
	BurnInRunTemplate         = v1alpha1.BurnInRunTemplate
	BurnInScheduleSpec        = v1alpha1.BurnInScheduleSpec
	BurnInScheduleStatus      = v1alpha1.BurnInScheduleStatus
	BurnInSinkSpec            = v1alpha1.BurnInSinkSpec
	BurnInSinkStatus          = v1alpha1.BurnInSinkStatus
	BurnInTestSpec            = v1alpha1.BurnInTestSpec
	BurnInTestStatus          = v1alpha1.BurnInTestStatus
	CancelPolicy              = v1alpha1.CancelPolicy
	Capability                = v1alpha1.Capability
	Comparison                = v1alpha1.Comparison
	ConfigMapSink             = v1alpha1.ConfigMapSink
	GPUInfo                   = v1alpha1.GPUInfo
	HostPathMount             = v1alpha1.HostPathMount
	NICInfo                   = v1alpha1.NICInfo
	NodeFingerprintSpec       = v1alpha1.NodeFingerprintSpec
	NodeFingerprintStatus     = v1alpha1.NodeFingerprintStatus
	NodeMetricSet             = v1alpha1.NodeMetricSet
	NodeSummary               = v1alpha1.NodeSummary
	NotEvaluated              = v1alpha1.NotEvaluated
	PrepareStep               = v1alpha1.PrepareStep
	ProfileTest               = v1alpha1.ProfileTest
	RunPhase                  = v1alpha1.RunPhase
	RunnerSpec                = v1alpha1.RunnerSpec
	ScheduleConcurrencyPolicy = v1alpha1.ScheduleConcurrencyPolicy
	SettledTest               = v1alpha1.SettledTest
	SinkType                  = v1alpha1.SinkType
	SoakSpec                  = v1alpha1.SoakSpec
	TargetSelector            = v1alpha1.TargetSelector
	TestAttempt               = v1alpha1.TestAttempt
	TestKind                  = v1alpha1.TestKind
	TestResult                = v1alpha1.TestResult
	TestScope                 = v1alpha1.TestScope
	TestVariant               = v1alpha1.TestVariant
	Threshold                 = v1alpha1.Threshold
	VendorImage               = v1alpha1.VendorImage
	Violation                 = v1alpha1.Violation
	WebhookSink               = v1alpha1.WebhookSink
	AdmissionPolicy           = v1alpha1.AdmissionPolicy
	DrainMode                 = v1alpha1.DrainMode
	DrainSpec                 = v1alpha1.DrainSpec
	FailureAction             = v1alpha1.FailureAction
	FailureHoldRecord         = v1alpha1.FailureHoldRecord
	FailurePolicy             = v1alpha1.FailurePolicy
	FailureTaintSpec          = v1alpha1.FailureTaintSpec
	PreflightCheck            = v1alpha1.PreflightCheck
	PreflightSpec             = v1alpha1.PreflightSpec
	RackPolicy                = v1alpha1.RackPolicy
	RackTray                  = v1alpha1.RackTray
	RackVerdict               = v1alpha1.RackVerdict
	ScaleUpDomainPolicy       = v1alpha1.ScaleUpDomainPolicy
	TopologyKind              = v1alpha1.TopologyKind
	TopologyVerdict           = v1alpha1.TopologyVerdict
	RunEstimate               = v1alpha1.RunEstimate
	TestEstimate              = v1alpha1.TestEstimate
	OTLPSink                  = v1alpha1.OTLPSink
	ObservedAcceleratorModes  = v1alpha1.ObservedAcceleratorModes
	AcceleratorModePolicy     = v1alpha1.AcceleratorModePolicy
	ManifestRef               = v1alpha1.ManifestRef
	FaultWatchSpec            = v1alpha1.FaultWatchSpec
	InventorySource           = v1alpha1.InventorySource
	StageResult               = v1alpha1.StageResult
	ExecutionOrder            = v1alpha1.ExecutionOrder
	SoakContinuity            = v1alpha1.SoakContinuity
	BurnInBaselineSpec        = v1alpha1.BurnInBaselineSpec
	RedfishSpec               = v1alpha1.RedfishSpec
	PairMatrixNode            = v1alpha1.PairMatrixNode
	PairMatrixSummary         = v1alpha1.PairMatrixSummary
	PairMatrixLink            = v1alpha1.PairMatrixLink
	PairPattern               = v1alpha1.PairPattern
	HardwareApplicability     = v1alpha1.HardwareApplicability
	CycleSpec                 = v1alpha1.CycleSpec
	S3Sink                    = v1alpha1.S3Sink
	ResolvedBaseline          = v1alpha1.ResolvedBaseline
	FleetGate                 = v1alpha1.FleetGate
	CycleStage                = v1alpha1.CycleStage
	PairSchedule              = v1alpha1.PairSchedule
	RedfishCABundle           = v1alpha1.RedfishCABundle
	BaselineRule              = v1alpha1.BaselineRule
	CycleProgress             = v1alpha1.CycleProgress
	PCIObservation            = v1alpha1.PCIObservation
	CycleMethod               = v1alpha1.CycleMethod
	BurnInFacilityCeilingSpec = v1alpha1.BurnInFacilityCeilingSpec
)

const (
	AttemptErrorRetry                                = v1alpha1.AttemptErrorRetry
	AttemptInitial                                   = v1alpha1.AttemptInitial
	AttemptRepeat                                    = v1alpha1.AttemptRepeat
	AttemptSegment                                   = v1alpha1.AttemptSegment
	CancelGraceful                                   = v1alpha1.CancelGraceful
	CancelImmediate                                  = v1alpha1.CancelImmediate
	CapabilitySYSLOG                                 = v1alpha1.CapabilitySYSLOG
	ConcurrencyAllow                                 = v1alpha1.ConcurrencyAllow
	ConcurrencyForbid                                = v1alpha1.ConcurrencyForbid
	ConditionComplete                                = v1alpha1.ConditionComplete
	ConditionEvidenceSufficient                      = v1alpha1.ConditionEvidenceSufficient
	ConditionNodeFingerprintDrifted                  = v1alpha1.ConditionNodeFingerprintDrifted
	ConditionPlanExpanded                            = v1alpha1.ConditionPlanExpanded
	ConditionRunAdmitted                             = v1alpha1.ConditionRunAdmitted
	ConditionSucceeded                               = v1alpha1.ConditionSucceeded
	ConditionThresholdsSound                         = v1alpha1.ConditionThresholdsSound
	EQ                                               = v1alpha1.EQ
	EventReasonHardwareDrift                         = v1alpha1.EventReasonHardwareDrift
	FinalizerCordonCleanup                           = v1alpha1.FinalizerCordonCleanup
	GTE                                              = v1alpha1.GTE
	KindCPUBench                                     = v1alpha1.KindCPUBench
	KindClockProbe                                   = v1alpha1.KindClockProbe
	KindComputeSmoke                                 = v1alpha1.KindComputeSmoke
	KindCustom                                       = v1alpha1.KindCustom
	KindDCGMDiag                                     = v1alpha1.KindDCGMDiag
	KindDiskIO                                       = v1alpha1.KindDiskIO
	KindFabricSoak                                   = v1alpha1.KindFabricSoak
	KindFingerprintProbe                             = v1alpha1.KindFingerprintProbe
	KindGPUBurn                                      = v1alpha1.KindGPUBurn
	KindGPUDirect                                    = v1alpha1.KindGPUDirect
	KindGemmSweep                                    = v1alpha1.KindGemmSweep
	KindHostHealth                                   = v1alpha1.KindHostHealth
	KindIBWriteBW                                    = v1alpha1.KindIBWriteBW
	KindMemoryBW                                     = v1alpha1.KindMemoryBW
	KindMemoryStress                                 = v1alpha1.KindMemoryStress
	KindNCCL                                         = v1alpha1.KindNCCL
	KindPowerSwing                                   = v1alpha1.KindPowerSwing
	KindTCPBaseline                                  = v1alpha1.KindTCPBaseline
	KindThermalSoak                                  = v1alpha1.KindThermalSoak
	LTE                                              = v1alpha1.LTE
	NEQ                                              = v1alpha1.NEQ
	PriorUnschedulableFalse                          = v1alpha1.PriorUnschedulableFalse
	PriorUnschedulableTrue                           = v1alpha1.PriorUnschedulableTrue
	ReasonFingerprintBaselineCaptured                = v1alpha1.ReasonFingerprintBaselineCaptured
	ReasonFingerprintDigestChanged                   = v1alpha1.ReasonFingerprintDigestChanged
	ReasonFingerprintSchemeChanged                   = v1alpha1.ReasonFingerprintSchemeChanged
	ReasonFingerprintStable                          = v1alpha1.ReasonFingerprintStable
	ReasonNoEvidence                                 = v1alpha1.ReasonNoEvidence
	ReasonRunAdmitted                                = v1alpha1.ReasonRunAdmitted
	ReasonRunForced                                  = v1alpha1.ReasonRunForced
	ReasonTargetsBusy                                = v1alpha1.ReasonTargetsBusy
	ReasonThresholdsReviewed                         = v1alpha1.ReasonThresholdsReviewed
	ReasonUnsoundThresholds                          = v1alpha1.ReasonUnsoundThresholds
	ReasonVariantsExpanded                           = v1alpha1.ReasonVariantsExpanded
	Required                                         = v1alpha1.Required
	RequiredIfMeasurable                             = v1alpha1.RequiredIfMeasurable
	RunCancelled                                     = v1alpha1.RunCancelled
	RunError                                         = v1alpha1.RunError
	RunFailed                                        = v1alpha1.RunFailed
	RunPassed                                        = v1alpha1.RunPassed
	RunPending                                       = v1alpha1.RunPending
	RunRunning                                       = v1alpha1.RunRunning
	RunSkipped                                       = v1alpha1.RunSkipped
	ScopeGroup                                       = v1alpha1.ScopeGroup
	ScopeNode                                        = v1alpha1.ScopeNode
	ScopePair                                        = v1alpha1.ScopePair
	SinkConfigMap                                    = v1alpha1.SinkConfigMap
	SinkPrometheus                                   = v1alpha1.SinkPrometheus
	SinkWebhook                                      = v1alpha1.SinkWebhook
	SyntheticResultAdmission                         = v1alpha1.SyntheticResultAdmission
	SyntheticResultResolve                           = v1alpha1.SyntheticResultResolve
	AdmissionQueue                                   = v1alpha1.AdmissionQueue
	AdmissionRefuse                                  = v1alpha1.AdmissionRefuse
	ConditionRackCapacity                            = v1alpha1.ConditionRackCapacity
	DefaultDrainTimeoutSeconds                       = v1alpha1.DefaultDrainTimeoutSeconds
	DefaultRackTopologyKey                           = v1alpha1.DefaultRackTopologyKey
	DrainEvict                                       = v1alpha1.DrainEvict
	DrainNone                                        = v1alpha1.DrainNone
	DrainRefuse                                      = v1alpha1.DrainRefuse
	FailureKeepCordoned                              = v1alpha1.FailureKeepCordoned
	FailureRelease                                   = v1alpha1.FailureRelease
	FailureTaint                                     = v1alpha1.FailureTaint
	PreflightDevicesAllocatable                      = v1alpha1.PreflightDevicesAllocatable
	PreflightHostnameLabel                           = v1alpha1.PreflightHostnameLabel
	PreflightNodeExists                              = v1alpha1.PreflightNodeExists
	PreflightNodeReady                               = v1alpha1.PreflightNodeReady
	PreflightNotHeld                                 = v1alpha1.PreflightNotHeld
	ReasonPreflightFailed                            = v1alpha1.ReasonPreflightFailed
	ReasonQueued                                     = v1alpha1.ReasonQueued
	ReasonRackSaturated                              = v1alpha1.ReasonRackSaturated
	ReasonRackWithinLimits                           = v1alpha1.ReasonRackWithinLimits
	ReasonStartingDeadlineExceeded                   = v1alpha1.ReasonStartingDeadlineExceeded
	PreflightConditionPrefix                         = v1alpha1.PreflightConditionPrefix
	PreflightDeviceCount                             = v1alpha1.PreflightDeviceCount
	PreflightFabricPrerequisites                     = v1alpha1.PreflightFabricPrerequisites
	PreflightImagesResolve                           = v1alpha1.PreflightImagesResolve
	PreflightOccupancyCheck                          = v1alpha1.PreflightOccupancyCheck
	ReasonPreflightCheckFailed                       = v1alpha1.ReasonPreflightCheckFailed
	ReasonPreflightCheckPassed                       = v1alpha1.ReasonPreflightCheckPassed
	ReasonRackRamping                                = v1alpha1.ReasonRackRamping
	ScopeRack                                        = v1alpha1.ScopeRack
	ScaleUpDomainAny                                 = v1alpha1.ScaleUpDomainAny
	ScaleUpDomainSame                                = v1alpha1.ScaleUpDomainSame
	TopologyFabricRail                               = v1alpha1.TopologyFabricRail
	TopologyPowerFeed                                = v1alpha1.TopologyPowerFeed
	TopologyScaleUpDomain                            = v1alpha1.TopologyScaleUpDomain
	ReasonFingerprintInventoryChanged                = v1alpha1.ReasonFingerprintInventoryChanged
	ManifestKeyDefault                               = v1alpha1.ManifestKeyDefault
	ConditionNodeFingerprintSoftwareDrifted          = v1alpha1.ConditionNodeFingerprintSoftwareDrifted
	ConditionAcceleratorModesVerified                = v1alpha1.ConditionAcceleratorModesVerified
	ReasonModesNotRecorded                           = v1alpha1.ReasonModesNotRecorded
	ReasonAcceleratorModeUndeclared                  = v1alpha1.ReasonAcceleratorModeUndeclared
	ReasonEvictionNotGranted                         = v1alpha1.ReasonEvictionNotGranted
	ReasonVerdictStaleHardwareChanged                = v1alpha1.ReasonVerdictStaleHardwareChanged
	ReasonModesAccepted                              = v1alpha1.ReasonModesAccepted
	ReasonSoftwareChanged                            = v1alpha1.ReasonSoftwareChanged
	SinkOTLP                                         = v1alpha1.SinkOTLP
	ManifestDefaultModelKey                          = v1alpha1.ManifestDefaultModelKey
	ConditionNodeFingerprintVerdictStale             = v1alpha1.ConditionNodeFingerprintVerdictStale
	ConditionRunStuck                                = v1alpha1.ConditionRunStuck
	ReasonDeadlineExceeded                           = v1alpha1.ReasonDeadlineExceeded
	ConditionRunStalled                              = v1alpha1.ConditionRunStalled
	ReasonProgressing                                = v1alpha1.ReasonProgressing
	ConditionRunProgressing                          = v1alpha1.ConditionRunProgressing
	ReasonNoProgress                                 = v1alpha1.ReasonNoProgress
	OrderTestMajor                                   = v1alpha1.OrderTestMajor
	KindDiskSoak                                     = v1alpha1.KindDiskSoak
	OrderNodeMajor                                   = v1alpha1.OrderNodeMajor
	KindCPUSoak                                      = v1alpha1.KindCPUSoak
	KindFabricBW                                     = v1alpha1.KindFabricBW
	KindHPLMxP                                       = v1alpha1.KindHPLMxP
	KindVRAMPattern                                  = v1alpha1.KindVRAMPattern
	BurnInPolicyName                                 = v1alpha1.BurnInPolicyName
	ReasonFacilityCeiling                            = v1alpha1.ReasonFacilityCeiling
	ReasonNotPermitted                               = v1alpha1.ReasonNotPermitted
	PairAllPairs                                     = v1alpha1.PairAllPairs
	SinkS3                                           = v1alpha1.SinkS3
	ApplicabilityExpected                            = v1alpha1.ApplicabilityExpected
	ConditionNodeFingerprintAcceleratorCountMismatch = v1alpha1.ConditionNodeFingerprintAcceleratorCountMismatch
	CycleMethodPowerCycle                            = v1alpha1.CycleMethodPowerCycle
	CycleStageAction                                 = v1alpha1.CycleStageAction
	CycleMethodReboot                                = v1alpha1.CycleMethodReboot
	KindRedfishOOB                                   = v1alpha1.KindRedfishOOB
	CycleStageProbe                                  = v1alpha1.CycleStageProbe
	ApplicabilityIfPresent                           = v1alpha1.ApplicabilityIfPresent
	CycleStageBaseline                               = v1alpha1.CycleStageBaseline
	CycleStageAwaitingReady                          = v1alpha1.CycleStageAwaitingReady
	MaxCycles                                        = v1alpha1.MaxCycles
	CycleMethodLinkFlap                              = v1alpha1.CycleMethodLinkFlap
	KindNodeCycle                                    = v1alpha1.KindNodeCycle
	PairRing                                         = v1alpha1.PairRing
	PairBipartite                                    = v1alpha1.PairBipartite
	PairRailByRail                                   = v1alpha1.PairRailByRail
)

// Label, annotation and taint keys follow the configured label domain
// (pkg/identity), so they are functions, not constants.
var (
	AnnotationCordonOwnerKey        = v1alpha1.AnnotationCordonOwnerKey
	AnnotationFabricRailsKey        = v1alpha1.AnnotationFabricRailsKey
	AnnotationFailureHoldKey        = v1alpha1.AnnotationFailureHoldKey
	AnnotationHeatExpectedKey       = v1alpha1.AnnotationHeatExpectedKey
	AnnotationLoadedSinceKey        = v1alpha1.AnnotationLoadedSinceKey
	AnnotationNodePowerWattsKey     = v1alpha1.AnnotationNodePowerWattsKey
	AnnotationPowerFeedsKey         = v1alpha1.AnnotationPowerFeedsKey
	AnnotationPriorUnschedulableKey = v1alpha1.AnnotationPriorUnschedulableKey
	AnnotationReleaseHoldKey        = v1alpha1.AnnotationReleaseHoldKey
	BMCCredentialLabelKey           = v1alpha1.BMCCredentialLabelKey
	FailureTaintKey                 = v1alpha1.FailureTaintKey
	LabelRequalifyKey               = v1alpha1.LabelRequalifyKey
	LabelScaleUpDomainKey           = v1alpha1.LabelScaleUpDomainKey
	LabelTrayKey                    = v1alpha1.LabelTrayKey
)

// Deprecated default-domain constants, kept so importers keep compiling; see
// the functions above.
const (
	AnnotationCordonOwner        = v1alpha1.AnnotationCordonOwner        //nolint:staticcheck // re-exported deprecated alias
	AnnotationFabricRails        = v1alpha1.AnnotationFabricRails        //nolint:staticcheck // re-exported deprecated alias
	AnnotationFailureHold        = v1alpha1.AnnotationFailureHold        //nolint:staticcheck // re-exported deprecated alias
	AnnotationHeatExpected       = v1alpha1.AnnotationHeatExpected       //nolint:staticcheck // re-exported deprecated alias
	AnnotationLoadedSince        = v1alpha1.AnnotationLoadedSince        //nolint:staticcheck // re-exported deprecated alias
	AnnotationNodePowerWatts     = v1alpha1.AnnotationNodePowerWatts     //nolint:staticcheck // re-exported deprecated alias
	AnnotationPowerFeeds         = v1alpha1.AnnotationPowerFeeds         //nolint:staticcheck // re-exported deprecated alias
	AnnotationPriorUnschedulable = v1alpha1.AnnotationPriorUnschedulable //nolint:staticcheck // re-exported deprecated alias
	AnnotationReleaseHold        = v1alpha1.AnnotationReleaseHold        //nolint:staticcheck // re-exported deprecated alias
	BMCCredentialLabel           = v1alpha1.BMCCredentialLabel           //nolint:staticcheck // re-exported deprecated alias
	DefaultFailureTaintKey       = v1alpha1.DefaultFailureTaintKey       //nolint:staticcheck // re-exported deprecated alias
	LabelRequalify               = v1alpha1.LabelRequalify               //nolint:staticcheck // re-exported deprecated alias
	LabelScaleUpDomain           = v1alpha1.LabelScaleUpDomain           //nolint:staticcheck // re-exported deprecated alias
	LabelTray                    = v1alpha1.LabelTray                    //nolint:staticcheck // re-exported deprecated alias
)
