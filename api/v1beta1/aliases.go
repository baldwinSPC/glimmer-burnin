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
	BurnInFacilityCeilingSpec = v1alpha1.BurnInFacilityCeilingSpec
)

const (
	AnnotationCordonOwner             = v1alpha1.AnnotationCordonOwner
	AnnotationHeatExpected            = v1alpha1.AnnotationHeatExpected
	AnnotationPriorUnschedulable      = v1alpha1.AnnotationPriorUnschedulable
	AttemptErrorRetry                 = v1alpha1.AttemptErrorRetry
	AttemptInitial                    = v1alpha1.AttemptInitial
	AttemptRepeat                     = v1alpha1.AttemptRepeat
	AttemptSegment                    = v1alpha1.AttemptSegment
	CancelGraceful                    = v1alpha1.CancelGraceful
	CancelImmediate                   = v1alpha1.CancelImmediate
	CapabilitySYSLOG                  = v1alpha1.CapabilitySYSLOG
	ConcurrencyAllow                  = v1alpha1.ConcurrencyAllow
	ConcurrencyForbid                 = v1alpha1.ConcurrencyForbid
	ConditionComplete                 = v1alpha1.ConditionComplete
	ConditionEvidenceSufficient       = v1alpha1.ConditionEvidenceSufficient
	ConditionNodeFingerprintDrifted   = v1alpha1.ConditionNodeFingerprintDrifted
	ConditionPlanExpanded             = v1alpha1.ConditionPlanExpanded
	ConditionRunAdmitted              = v1alpha1.ConditionRunAdmitted
	ConditionSucceeded                = v1alpha1.ConditionSucceeded
	ConditionThresholdsSound          = v1alpha1.ConditionThresholdsSound
	EQ                                = v1alpha1.EQ
	EventReasonHardwareDrift          = v1alpha1.EventReasonHardwareDrift
	FinalizerCordonCleanup            = v1alpha1.FinalizerCordonCleanup
	GTE                               = v1alpha1.GTE
	KindCPUBench                      = v1alpha1.KindCPUBench
	KindClockProbe                    = v1alpha1.KindClockProbe
	KindComputeSmoke                  = v1alpha1.KindComputeSmoke
	KindCustom                        = v1alpha1.KindCustom
	KindDCGMDiag                      = v1alpha1.KindDCGMDiag
	KindDiskIO                        = v1alpha1.KindDiskIO
	KindFabricSoak                    = v1alpha1.KindFabricSoak
	KindFingerprintProbe              = v1alpha1.KindFingerprintProbe
	KindGPUBurn                       = v1alpha1.KindGPUBurn
	KindGPUDirect                     = v1alpha1.KindGPUDirect
	KindGemmSweep                     = v1alpha1.KindGemmSweep
	KindHostHealth                    = v1alpha1.KindHostHealth
	KindIBWriteBW                     = v1alpha1.KindIBWriteBW
	KindMemoryBW                      = v1alpha1.KindMemoryBW
	KindMemoryStress                  = v1alpha1.KindMemoryStress
	KindNCCL                          = v1alpha1.KindNCCL
	KindPowerSwing                    = v1alpha1.KindPowerSwing
	KindTCPBaseline                   = v1alpha1.KindTCPBaseline
	KindThermalSoak                   = v1alpha1.KindThermalSoak
	LTE                               = v1alpha1.LTE
	NEQ                               = v1alpha1.NEQ
	PriorUnschedulableFalse           = v1alpha1.PriorUnschedulableFalse
	PriorUnschedulableTrue            = v1alpha1.PriorUnschedulableTrue
	ReasonFingerprintBaselineCaptured = v1alpha1.ReasonFingerprintBaselineCaptured
	ReasonFingerprintDigestChanged    = v1alpha1.ReasonFingerprintDigestChanged
	ReasonFingerprintSchemeChanged    = v1alpha1.ReasonFingerprintSchemeChanged
	ReasonFingerprintStable           = v1alpha1.ReasonFingerprintStable
	ReasonNoEvidence                  = v1alpha1.ReasonNoEvidence
	ReasonRunAdmitted                 = v1alpha1.ReasonRunAdmitted
	ReasonRunForced                   = v1alpha1.ReasonRunForced
	ReasonTargetsBusy                 = v1alpha1.ReasonTargetsBusy
	ReasonThresholdsReviewed          = v1alpha1.ReasonThresholdsReviewed
	ReasonUnsoundThresholds           = v1alpha1.ReasonUnsoundThresholds
	ReasonVariantsExpanded            = v1alpha1.ReasonVariantsExpanded
	Required                          = v1alpha1.Required
	RequiredIfMeasurable              = v1alpha1.RequiredIfMeasurable
	RunCancelled                      = v1alpha1.RunCancelled
	RunError                          = v1alpha1.RunError
	RunFailed                         = v1alpha1.RunFailed
	RunPassed                         = v1alpha1.RunPassed
	RunPending                        = v1alpha1.RunPending
	RunRunning                        = v1alpha1.RunRunning
	RunSkipped                        = v1alpha1.RunSkipped
	ScopeGroup                        = v1alpha1.ScopeGroup
	ScopeNode                         = v1alpha1.ScopeNode
	ScopePair                         = v1alpha1.ScopePair
	SinkConfigMap                     = v1alpha1.SinkConfigMap
	SinkPrometheus                    = v1alpha1.SinkPrometheus
	SinkWebhook                       = v1alpha1.SinkWebhook
	SyntheticResultAdmission          = v1alpha1.SyntheticResultAdmission
	SyntheticResultResolve            = v1alpha1.SyntheticResultResolve
	AdmissionQueue                    = v1alpha1.AdmissionQueue
	AdmissionRefuse                   = v1alpha1.AdmissionRefuse
	AnnotationFailureHold             = v1alpha1.AnnotationFailureHold
	AnnotationNodePowerWatts          = v1alpha1.AnnotationNodePowerWatts
	AnnotationReleaseHold             = v1alpha1.AnnotationReleaseHold
	ConditionRackCapacity             = v1alpha1.ConditionRackCapacity
	DefaultDrainTimeoutSeconds        = v1alpha1.DefaultDrainTimeoutSeconds
	DefaultFailureTaintKey            = v1alpha1.DefaultFailureTaintKey
	DefaultRackTopologyKey            = v1alpha1.DefaultRackTopologyKey
	DrainEvict                        = v1alpha1.DrainEvict
	DrainNone                         = v1alpha1.DrainNone
	DrainRefuse                       = v1alpha1.DrainRefuse
	FailureKeepCordoned               = v1alpha1.FailureKeepCordoned
	FailureRelease                    = v1alpha1.FailureRelease
	FailureTaint                      = v1alpha1.FailureTaint
	PreflightDevicesAllocatable       = v1alpha1.PreflightDevicesAllocatable
	PreflightHostnameLabel            = v1alpha1.PreflightHostnameLabel
	PreflightNodeExists               = v1alpha1.PreflightNodeExists
	PreflightNodeReady                = v1alpha1.PreflightNodeReady
	PreflightNotHeld                  = v1alpha1.PreflightNotHeld
	ReasonPreflightFailed             = v1alpha1.ReasonPreflightFailed
	ReasonQueued                      = v1alpha1.ReasonQueued
	ReasonRackSaturated               = v1alpha1.ReasonRackSaturated
	ReasonRackWithinLimits            = v1alpha1.ReasonRackWithinLimits
	ReasonStartingDeadlineExceeded    = v1alpha1.ReasonStartingDeadlineExceeded
	PreflightConditionPrefix          = v1alpha1.PreflightConditionPrefix
	PreflightDeviceCount              = v1alpha1.PreflightDeviceCount
	PreflightFabricPrerequisites      = v1alpha1.PreflightFabricPrerequisites
	PreflightImagesResolve            = v1alpha1.PreflightImagesResolve
	PreflightOccupancyCheck           = v1alpha1.PreflightOccupancyCheck
	ReasonPreflightCheckFailed        = v1alpha1.ReasonPreflightCheckFailed
	ReasonPreflightCheckPassed        = v1alpha1.ReasonPreflightCheckPassed
	AnnotationLoadedSince             = v1alpha1.AnnotationLoadedSince
	LabelTray                         = v1alpha1.LabelTray
	ReasonRackRamping                 = v1alpha1.ReasonRackRamping
	ScopeRack                         = v1alpha1.ScopeRack
	AnnotationFabricRails             = v1alpha1.AnnotationFabricRails
	AnnotationPowerFeeds              = v1alpha1.AnnotationPowerFeeds
	LabelScaleUpDomain                = v1alpha1.LabelScaleUpDomain
	ScaleUpDomainAny                  = v1alpha1.ScaleUpDomainAny
	ScaleUpDomainSame                 = v1alpha1.ScaleUpDomainSame
	TopologyFabricRail                = v1alpha1.TopologyFabricRail
	TopologyPowerFeed                 = v1alpha1.TopologyPowerFeed
	TopologyScaleUpDomain             = v1alpha1.TopologyScaleUpDomain
	KindVRAMPattern                   = v1alpha1.KindVRAMPattern
)
