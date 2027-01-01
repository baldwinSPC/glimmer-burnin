package contract

import (
	"fmt"
	"sort"
	"strings"
)

// Metric naming rules.
//
// Metric names cross a repository boundary: a runner emits them, this operator
// evaluates thresholds against them, and an external control plane stores and
// charts them. Nothing reconciles a disagreement, so the name IS the contract.
//
// These are CANONICAL names — the ones that appear in a BurnInRun's status and
// in a delivered envelope. They are not the runner's stdout format. A runner
// prints whatever key=value pairs suit it (the compute-smoke runner uses
// snake_case, e.g. "nonfinite_count"), and the TestKind's result parser
// normalises those keys to the canonical names below. Keeping the two separate
// means a runner's output format can change without breaking every stored
// verdict, and lets already-published runner images stay valid.
//
// The rules:
//
//  1. A metric carrying a physical unit MUST end in a registered unit suffix
//     (see UnitSuffixes). "bandwidth" is not a metric name; "bandwidthGbps" is.
//     A bare unit is not a name either: "tflops" says nothing about what was
//     measured, so the canonical form is "throughputTflops".
//  2. A dimensionless counter MUST NOT carry a unit suffix.
//  3. Names are lowerCamelCase.
//
// Rule 1 is why bandwidthGbps and busBandwidthGBs coexist rather than one being
// renamed to match the other. They are not the same quantity: ib_write_bw
// reports raw link throughput, while NCCL bus bandwidth is a derived figure
// scaled by the collective's communication pattern. Normalising them to a
// single unit would make two different measurements look interchangeable, which
// is a worse failure than an inconsistent-looking pair of names. The unit suffix
// is what keeps them honestly distinguishable.
//
// The same reasoning governs when to mint a new name rather than reuse one.
// Sharing a name across two differently-obtained figures is the failure the
// convention exists to prevent, so an unwarmed single-launch throughput
// (throughputTflops) and a figure sustained across a multi-minute burn
// (sustainedThroughputTflops) are separate metrics even though both are TFLOPS.
// Collapsing them would make one of them thresholdable by accident.
//
// # Why a metric with no number in it is registered at all
//
// Some of what a runner reports is a LABEL, not a measurement: a GPU's name, a
// driver version, clockprobe's "pdWedgeSuspected=true|false|unknown". Those
// names obey the grammar, carry no unit suffix, and are perfectly legitimate
// evidence — but a threshold is evaluated by parsing the value as a float64, so
// a gate on one of them fails closed on EVERY node, forever, and the failure
// reads as a hardware verdict on healthy hardware.
//
// Left unregistered, nothing catches that: the grammar passes, UnitOf answers
// UnitNone (which is the legitimate dimensionless-counter case), and
// SafeToThresholdOn answers true because the registry is an open world. So a
// label-valued metric this project OWNS is registered with ThresholdUse
// Evidence precisely so SafeToThresholdOn answers false and an authoring-time
// linter refuses the gate while its author is still there to fix it. Its
// Description is the text the linter reports, so it names the values the metric
// actually takes and says what to gate on instead.
//
// This is a registration rule for FIRST-PARTY runners only. A third-party
// runner's label-valued metric stays outside the registry and stays permitted,
// which is the open-world rule doing its job.

// Unit is a physical unit a metric can be expressed in.
type Unit string

const (
	UnitGigabitsPerSecond  Unit = "Gbps" // link/wire throughput, as interconnect vendors quote it
	UnitGigabytesPerSecond Unit = "GBs"  // memory and collective bandwidth, as NCCL/DCGM report it
	UnitMegabytesPerSecond Unit = "MBs"
	UnitMicroseconds       Unit = "Us"
	UnitMilliseconds       Unit = "Ms"
	UnitSeconds            Unit = "S"
	UnitCelsius            Unit = "C"
	UnitWatts              Unit = "W"
	UnitPercent            Unit = "Pct"
	UnitTeraflops          Unit = "Tflops"
	UnitGigaflops          Unit = "Gflops" // a CPU's scale; Tflops would read 0.0156 for one core
	// UnitMegahertz is how every driver and every clock probe quotes a core or
	// memory clock, so it is the unit the measurement arrives in. The alternative
	// — normalising clocks to a percentage of the rated boost clock — throws away
	// the absolute figure and requires the runner to know a per-SKU nameplate
	// constant it may not have. sustainedClockPct carries the portable ratio;
	// this unit carries the measurement it was computed from.
	UnitMegahertz Unit = "MHz"
	// UnitGigabytes is a CAPACITY in decimal gigabytes (1e9 bytes), as drive and
	// memory vendors quote it. Deliberately not GiB: a "4 TB" drive should read
	// as roughly 4000 here, not 3726. It cannot be confused with GBs under the
	// suffix rule below, because GBs is checked first.
	UnitGigabytes Unit = "GB"
	// UnitLitersPerMinute is a coolant flow, as Redfish's CoolantConnector
	// FlowLitersPerMinute reports it (#680). Without it a flow floor would be
	// registered as a dimensionless counter.
	UnitLitersPerMinute Unit = "Lpm"

	// UnitNone marks a dimensionless counter. It has no suffix by rule 2.
	UnitNone Unit = ""
)

// UnitSuffixes are the suffixes a dimensional metric name may end in.
//
// Order matters: longer suffixes are checked first so "busBandwidthGBs" is not
// mistaken for a name ending in the UnitSeconds suffix "S".
var UnitSuffixes = []Unit{
	UnitGigabitsPerSecond,
	UnitGigabytesPerSecond,
	UnitMegabytesPerSecond,
	UnitGigabytes,
	UnitTeraflops,
	UnitGigaflops,
	UnitMegahertz,
	UnitLitersPerMinute,
	UnitMicroseconds,
	UnitMilliseconds,
	UnitPercent,
	UnitCelsius,
	UnitWatts,
	UnitSeconds,
}

// ThresholdUse says whether a registered metric is a number acceptance may be
// decided on, or one that is only worth recording.
//
// The distinction is not cosmetic. throughputTflops from compute-smoke is a
// single unwarmed kernel launch: it proves the arch-correct instruction path
// executed, and its magnitude is dominated by launch overhead. A profile author
// who writes `throughputTflops >= 90` gets a threshold that passes or fails on
// scheduling noise, and every resulting verdict — pass or fail — is meaningless
// while looking exactly like a hardware judgement. Marking such metrics lets a
// caller reject that threshold at admission, when the author can still fix it,
// instead of at verdict time when a node has already been condemned.
//
// It is a tri-state rather than a bool so that "nobody decided" is
// distinguishable from "decided: not thresholdable". A new registry entry that
// forgets the field is caught by TestRegistryIsSelfConsistent rather than
// silently inheriting whichever answer the zero value happens to encode.
type ThresholdUse string

const (
	// ThresholdUseUnspecified is the zero value: the metric has not been
	// classified. It is not a valid state for a registered metric.
	ThresholdUseUnspecified ThresholdUse = ""
	// ThresholdUseAcceptance means a threshold against this metric decides a
	// real property of the hardware.
	ThresholdUseAcceptance ThresholdUse = "Acceptance"
	// ThresholdUseEvidence means the metric is recorded as context — a liveness
	// signal, or a nameplate constant read back from the driver — and is not
	// safe to threshold on. The metric's Description says why.
	ThresholdUseEvidence ThresholdUse = "Evidence"
)

// Aggregation says how a metric COMBINES when the same test runs more than once
// and one verdict must be rendered across all of it.
//
// Nothing consumes this yet. It exists because the answer is a property of the
// MEASURAND and belongs beside the name, not in a per-metric switch inside the
// reconciler — that would be exactly the contract-shaped knowledge CLAUDE.md
// keeps out of it, and it would have to be rewritten by anyone adding a metric.
//
// The rules are not interchangeable and picking the wrong one is silent:
//
//	Sum   a per-window count. Two windows of three miscompares is six.
//	Min   a floor, where the WORST window is the verdict. A soak that held
//	      83% of rated clock for eleven hours and 40% for one hour is a part
//	      that dropped to 40%; averaging it would certify the drop away.
//	Max   a ceiling, same reasoning inverted: peak temperature is the peak
//	      across the whole soak, not the peak of the last segment.
//	Last  a nameplate, an identity, or a LIFETIME total the runner already
//	      reports absolutely. Summing a lifetime total across windows
//	      multiplies it by the number of windows.
//	Attribution  the identity of the device behind the kind's attributed
//	      figure (see AttributionSubject). It is carried from the SAME window
//	      whose reading of that figure the aggregate kept, so a soak whose
//	      slowest window was the third names the third window's slowest
//	      device, not the last window's. Where the kind has no subject, or
//	      the subject is not a Min or Max, it behaves as Last.
type Aggregation string

const (
	// AggUnspecified is the zero value and is not valid for a registered
	// metric — TestRegistryIsSelfConsistent refuses it, so "nobody decided"
	// cannot inherit whichever answer the zero value happens to encode. That is
	// the same discipline ThresholdUse uses and for the same reason.
	AggUnspecified Aggregation = ""
	AggSum         Aggregation = "Sum"
	AggMin         Aggregation = "Min"
	AggMax         Aggregation = "Max"
	AggLast        Aggregation = "Last"
	AggAttribution Aggregation = "Attribution"
)

// AggregationFor returns how a metric combines across windows.
//
// An UNREGISTERED metric aggregates Last, deliberately. The registry is an open
// world and a third-party runner's name is legitimate, but inventing Sum or Min
// semantics for a name nothing has declared would be this operator deciding what
// somebody else's measurement means — and getting it wrong silently, which is
// the failure mode every rule in this file exists to prevent. Last is not a
// SAFE answer for a gate, though: a per-window count folded by Last shows only
// the final window. So a segmented soak may not GATE on an unregistered name at
// all — the operator refuses it at plan time — and Last only ever decides what
// such a name looks like as evidence.
func AggregationFor(name string) Aggregation {
	if m, ok := lookup(ResolveMetric(name)); ok {
		return m.Aggregation
	}
	return AggLast
}

// Metric is a registered, canonical metric.
type Metric struct {
	Name string
	Unit Unit
	// Description says what the number means, not merely what it is called.
	// Two bandwidth figures in different units are only safe to store side by
	// side if a reader can tell which one they are looking at.
	Description string
	// ThresholdUse says whether acceptance may be decided on this metric.
	// Every registered metric must state one explicitly.
	ThresholdUse ThresholdUse
	// Aggregation says how the metric combines across repeated windows. Every
	// registered metric must state one explicitly; see Aggregation.
	Aggregation Aggregation
	// Combination says how the metric combines across the REPORTERS of one
	// test — the ranks of a Group — as distinct from Aggregation, which is
	// across repeated windows of one reporter. See Combination.
	//
	// Unlike ThresholdUse and Aggregation this may be left unset, because its
	// zero value is the SAFE answer rather than a silent guess: an unclassified
	// metric is not merged at all, and a threshold on it fails closed.
	Combination Combination
	// MayBeUnmeasurable marks a metric that is legitimately `n/a` — a POSITIVE
	// claim, never an omission — on EVERY single-device node: the cross-device
	// spreads (nothing to spread across) and the peer-bandwidth matrices (no
	// peer path with one accelerator). The default applicability, Required,
	// fails closed on n/a — so a `Required` gate on one of these fails every
	// single-device node forever, on the one phase never retried, and the
	// failure reads as a hardware verdict. verdict.ValidateThresholdsForKind
	// reads this to advise RequiredIfMeasurable at authoring time; it changes
	// nothing about evaluation, which still fails closed exactly as before.
	//
	// Deliberately NARROWER than "may be n/a on SOME hardware" — eccErrors and
	// remappedRows are also n/a on some SKUs (a part with no ECC subsystem),
	// but only some, and a fleet whose parts all have ECC legitimately writes
	// `eccErrors Equal 0` with the default Required applicability. Flagging
	// every gate on those two would be noise on the common case rather than
	// advice about a real trap (#405) — they stay false here on purpose; see
	// their own registry comments.
	MayBeUnmeasurable bool
	// FaultCounter marks a dimensionless count of faults whose healthy value is
	// zero: ECC and Xid events, miscompares, link errors. A comparison reads it
	// to apply an absolute rule (any rise over a zero baseline is a regression)
	// where a relative change from zero is undefined. It is opt-in: a count of
	// iterations or samples is a Sum too, and rising is its normal state.
	FaultCounter bool
}

// Combination says how a metric combines across the reporters of a single
// test — today, the ranks of a Group.
//
// It exists because Aggregation cannot answer this question, and the two
// disagree in exactly the cases that matter. gpuTempC aggregates Max across
// windows and Max is also right across ranks; miscompares is Sum on both. But
// elapsedS is Sum across windows and Max across ranks — eight ranks running 300s
// took 300s, not 2400s — and remappedRows is Last across windows, which across
// ranks means "whatever rank 0 said", the precise defect this type was added to
// fix (#121).
//
// The zero value is unclassified and is deliberately the conservative one. A
// Group merge drops an unclassified key rather than electing a winner for it, so
// a metric nobody has thought about fails a threshold closed instead of
// certifying every node in the group on one rank's evidence.
type Combination string

const (
	// CombineUnclassified is the zero value: nobody has said how this metric
	// combines across ranks, so nothing may claim it describes the group.
	CombineUnclassified Combination = ""
	// CombineCollective means one value describes the whole group and every
	// rank is reporting the same measurand — a collective's bus bandwidth, or a
	// label like gpuName. The lowest rank's answer stands.
	CombineCollective Combination = "Collective"
	// CombineSum, CombineMax and CombineMin combine per-reporter readings the
	// obvious way. The direction is the metric's, not the operator's guess:
	// Max for a temperature keeps the hottest node, Sum for a fault counter
	// keeps every rank's faults, Min for a bandwidth keeps the slowest.
	CombineSum Combination = "Sum"
	CombineMax Combination = "Max"
	CombineMin Combination = "Min"
)

// CombinationFor returns how a metric combines across the reporters of one test.
//
// An UNREGISTERED metric is unclassified, and so is a registered one that has
// not stated a Combination. Both mean the same thing and both fail closed: this
// operator inventing Sum or Max semantics for a measurement nobody declared is
// how a group-wide claim comes to rest on one member, which is the whole of
// #121.
func CombinationFor(name string) Combination {
	if m, ok := lookup(ResolveMetric(name)); ok {
		return m.Combination
	}
	return CombineUnclassified
}

// attributionSubjects names, per kind, the canonical metric whose WORST device
// worstDeviceIndex and worstDevicePciBusId identify: the primaryKey the
// kind's runner passes to devices::fold (runners/*/device_fold.h). It is the
// kind's property, not the metric's — gemm-sweep attributes its worst error
// and the soak family its slowest clock — which is why it is a table keyed by
// kind rather than a field on Metric. runners/devicefold_test.go reads every
// runner's fold call and refuses a disagreement with this table.
var attributionSubjects = map[TestKind]string{
	KindThermalSoak:  "sustainedClockPct",
	KindGPUBurn:      "sustainedClockPct",
	KindPowerSwing:   "sustainedClockPct",
	KindClockProbe:   "sustainedClockPct",
	KindGemmSweep:    "maxRelativeError",
	KindMemoryBW:     "memoryBandwidthGBs",
	KindComputeSmoke: "nonfiniteCount",
	KindVRAMPattern:  "vramCoveragePct",
	KindPCIeLinkSoak: "pcieBandwidthMinGBs",
	// The slowest device's read path is the worst device: a degraded PCIe
	// path between one GPU and the storage shows there first.
	KindGPUDirectStorage: "gdsReadBandwidthGBs",
	KindP2PLinkSoak:      "p2pLinkMinBandwidthGBs",
}

// AttributionSubject returns the metric a kind's Attribution-aggregated names
// (worstDeviceIndex, worstDevicePciBusId) explain, and whether there is one.
//
// A segmented soak folds those names by following this metric: when a window's
// reading of the subject becomes the aggregate (a new Min for a floor, a new
// Max for a ceiling), that window's attribution comes with it, and otherwise
// the attribution already held stays. An index and the value it explains that
// came from two different windows would name a device that was never the
// worst, which is worse than naming none.
func AttributionSubject(kind TestKind) (string, bool) {
	name, ok := attributionSubjects[kind]
	return name, ok
}

// retiredNames maps, per kind, a metric name the kind's runner NO LONGER
// reports to the name it reports the same measurand under now. It exists for
// the authoring-time linter, which tells a profile author still gating on the
// old name what to write instead — a gate on a name the runner never emits is
// not satisfied by anything and fails closed on every node.
var retiredNames = map[TestKind]map[string]string{
	// #628: host-health's lifetime uncorrected ECC total was published as
	// eccErrors, the name the soak family uses for a per-window delta.
	KindHostHealth: {"eccErrors": "eccUncorrectedLifetime"},
}

// ReplacementFor returns the name a kind now reports a retired metric under,
// and whether name is retired for that kind.
func ReplacementFor(kind TestKind, name string) (string, bool) {
	r, ok := retiredNames[kind][name]
	return r, ok
}

// SafeToThresholdOn reports whether a threshold against this metric decides
// something real. An unclassified entry answers false: the registry not having
// an opinion is not the same as the metric being sound to gate a fleet on.
func (m Metric) SafeToThresholdOn() bool {
	return m.ThresholdUse == ThresholdUseAcceptance
}

// ECCModeUnsupported is the eccMode value a runner emits when the part has NO
// ECC subsystem at all: every GPU on the node answered N/A for its ECC mode.
// It is the only state in which an ECC counter may be declared unmeasurable
// rather than omitted. Runners print it verbatim; a consumer should compare
// against this constant rather than copy the literal.
const ECCModeUnsupported = "unsupported"

// registry holds the metrics the project itself emits. It is intentionally not
// a closed world: a runner may emit a metric that is not registered, and that
// is allowed so long as the name obeys the grammar. The registry exists to stop
// the names we DO own from drifting apart, not to forbid new measurements.
var registry = map[string]Metric{
	// --- Interconnect and collective bandwidth -----------------------------
	"bandwidthGbps": {
		Name: "bandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "raw RDMA write throughput on a link, as reported by ib_write_bw. gpudirect-rdma reports the same measurand into device memory, for the weakest of its GPU and NIC pairs",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"messageBytes": {
		Name: "messageBytes", Unit: UnitNone,
		Description:  "the RDMA message size, in bytes, the bandwidth phase actually ran. It differs from the requested size when the runner reduced the plan to fit RLIMIT_MEMLOCK (see memlockReduced). Evidence: the figure beside it is only as meaningful as the plan that produced it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"queuePairs": {
		Name: "queuePairs", Unit: UnitNone,
		Description:  "the number of RDMA queue pairs the bandwidth phase actually ran, after any reduction to fit RLIMIT_MEMLOCK. Evidence, not a gate",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"bandwidthWindowS": {
		Name: "bandwidthWindowS", Unit: UnitSeconds,
		Description:  "the seconds the bandwidth phase actually ran, which is the run's duration less the slice reserved for the latency phase. Evidence: elapsedS and durationRequestedS describe the whole execution, this one the bandwidth window",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"memlockReduced": {
		Name: "memlockReduced", Unit: UnitNone,
		Description:  "1 when the runner shrank the message size or queue-pair count to fit the container's RLIMIT_MEMLOCK, 0 when the requested plan ran. A reduced run still measures a healthy bandwidthGbps, so this is the only machine-readable sign that the node's memlock ceiling will make a real RDMA workload fail. Evidence: a flag has no ordering a threshold could use",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tcpThroughputGbps": {
		Name: "tcpThroughputGbps", Unit: UnitGigabitsPerSecond,
		Description:  "TCP throughput between two nodes, as reported by iperf3. Deliberately NOT bandwidthGbps: that is an RDMA verbs measurement and this is a kernel-stack one over a different path, and a profile running both would otherwise have the second silently overwrite the first — which is exactly the comparison the test exists to enable",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"minBandwidthGbps": {
		Name: "minBandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "the WORST window of a fabric soak, over every ACTIVE rail and both directions the soak rotates through. The figure a link is accepted on: a soak that averaged fine and spent ninety seconds at a third of line rate has found a marginal optic, and the mean hides it completely",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// #726: fabric-soak rotates its windows across every rail pair and both
	// directions, and minBandwidthGbps is the floor over all of them. These say
	// where that floor was.
	"forwardMinBandwidthGbps": {
		Name: "forwardMinBandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "the worst fabric-soak window in the forward direction (the client node writing to the server node), over every rail. Omitted when no forward window completed",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"reverseMinBandwidthGbps": {
		Name: "reverseMinBandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "the worst fabric-soak window in the reverse direction (the server node writing to the client node), over every rail. A transmit side failing warm shows here and not in the forward figure. Omitted when no reverse window completed",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"directionImbalancePct": {
		Name: "directionImbalancePct", Unit: UnitPercent,
		Description:  "how far apart the two directions' worst fabric-soak windows are: (better − worse) / better × 100 of forwardMinBandwidthGbps and reverseMinBandwidthGbps. A ceiling. Omitted when either direction completed no window",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"railBandwidthSpreadPct": {
		Name: "railBandwidthSpreadPct", Unit: UnitPercent,
		Description:       "spread of the per-rail worst fabric-soak window across the node's rail pairs: (best − worst) / best × 100. One rail on a narrow or marginal link reads high here while the others pass. n/a on a node with one rail, so gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"railMinBandwidths": {
		Name: "railMinBandwidths", Unit: UnitNone,
		Description:  "a LABEL: each rail's worst fabric-soak window as comma-separated <device>/<port>=<Gb/s>, keyed by the client node's rail. Evidence for which rail set minBandwidthGbps; gate on minBandwidthGbps or railBandwidthSpreadPct instead",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// #656: gpudirect-rdma measures every GPU with a NUMA-local NIC and
	// reports the weakest pair as bandwidthGbps. These say which path and
	// which pair.
	"gpudirectPath": {
		Name: "gpudirectPath", Unit: UnitNone,
		Description:  "a LABEL: the GPUDirect RDMA path gpudirect-rdma measured over on the client node — \"dmabuf\" (ibv_reg_dmabuf_mr, preferred), \"peermem\" (a peer-memory provider such as nvidia_peermem), or \"dmabuf+peermem\" when the node's GPUs differ. Evidence: a fleet moving from nvidia_peermem to dma-buf sees it here; gate on bandwidthGbps",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuNicBandwidths": {
		Name: "gpuNicBandwidths", Unit: UnitNone,
		Description:  "a LABEL: each gpudirect-rdma round's average RDMA write bandwidth into device memory as comma-separated <gpu pci address>@<device>/<port>=<Gb/s>, keyed by the client node's GPU and NIC. Evidence for which pair set bandwidthGbps; gate on bandwidthGbps instead",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"worstRail": {
		Name: "worstRail", Unit: UnitNone,
		Description:  "a LABEL: the rail pair, client<->server as <device>/<port>, whose worst window was the lowest of the fabric soak. Names the last segment's worst rail; not a quantity",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"railsSoaked": {
		Name: "railsSoaked", Unit: UnitNone,
		Description:  "how many rail pairs the fabric soak rotated its windows across, each in both directions. Context for minBandwidthGbps: one rail soaked on a node with eight is a different claim from eight",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"meanBandwidthGbps": {
		Name: "meanBandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "mean across a fabric soak's windows. Evidence: its distance from minBandwidthGbps is what says whether a link is steadily slow or intermittently bad, which are different repairs",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"p1BandwidthGbps": {
		Name: "p1BandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "1st percentile across a fabric soak's windows, nearest-rank. On a long soak a better floor than the single minimum, which one scheduling hiccup can drag down",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"bandwidthStdDevGbps": {
		Name: "bandwidthStdDevGbps", Unit: UnitGigabitsPerSecond,
		Description:  "spread across a fabric soak's windows. A flapping link and a steadily slow one both have a low minimum; only the flapping one has a wide spread, and telling them apart decides whether an optic or a cable budget is at fault",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"peakBandwidthGbps": {
		Name: "peakBandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "best single-iteration RDMA write throughput on a link; the average (bandwidthGbps) is the figure a link is accepted on, since one good iteration does not survive a marginal cable",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The shape of a message-size sweep, summarised. The per-size points are
	// the bounded families in sweep.go; these two say where the curve flattens
	// and what it flattens at. Emitted only when a sweep has at least three
	// sizes — with fewer there is no curve to find a knee on, and the runner
	// omits them rather than report a knee that is just the smallest size.
	"bandwidthPlateauGbps": {
		Name: "bandwidthPlateauGbps", Unit: UnitGigabitsPerSecond,
		Description: "the flat top of an ib-write-bw message-size sweep: the mean RDMA write bandwidth of every " +
			"swept size within 10% of the sweep's best. Steadier than the single best point, which one lucky " +
			"size can set; emitted only for a sweep of three or more sizes",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"bandwidthKneeBytes": {
		Name: "bandwidthKneeBytes", Unit: UnitNone,
		Description: "the knee of an ib-write-bw message-size sweep: the SMALLEST swept size whose bandwidth " +
			"reached half of bandwidthPlateauGbps (the half-performance message length). A link whose small " +
			"messages degrade moves its knee to larger sizes while its plateau, and bandwidthGbps, stay " +
			"healthy — the shape a single-size gate cannot see. Quantised to the sizes swept; gate it " +
			"LessThanOrEqual. Emitted only for a sweep of three or more sizes",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"busBandwidthPlateauGBs": {
		Name: "busBandwidthPlateauGBs", Unit: UnitGigabytesPerSecond,
		Description: "the flat top of an nccl message-size sweep: the mean bus bandwidth of every swept size " +
			"within 10% of the sweep's best (busBandwidthGBs). Emitted only for a sweep of three or more sizes",
		Aggregation:  AggMin,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"busBandwidthKneeBytes": {
		Name: "busBandwidthKneeBytes", Unit: UnitNone,
		Description: "the knee of an nccl message-size sweep: the SMALLEST swept size whose bus bandwidth reached " +
			"half of busBandwidthPlateauGBs. Moves right when small-message collectives degrade while the " +
			"peak stays healthy. Quantised to the sizes swept; gate it LessThanOrEqual. Emitted only for a " +
			"sweep of three or more sizes",
		Aggregation:  AggMax,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"busBandwidthGBs": {
		Name: "busBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description: "NCCL bus bandwidth: algorithm bandwidth scaled by the collective's communication pattern. " +
			"NAMED THE SAME AT EVERY SCOPE AND FOR EVERY COLLECTIVE (Pair's cross-node all-reduce, Group's, and " +
			"Node's intra-node all-reduce/allgather/reducescatter/alltoall), a deliberate decision against the " +
			"registry's own 'two differently-obtained figures under one name' rule: it is warranted here because " +
			"the SAME nccl-tests formula computes it in every case (busBandwidth(algbw, nranks) is one function, " +
			"reused, not reimplemented per scope), Scope on the TestResult already discriminates a link's number " +
			"from a collective's, and a threshold is written per BurnInTest rather than globally on the metric " +
			"name — so nothing ever compares a Node-scope reading against a Pair-scope gate by accident. Contrast " +
			"throughputTflops vs sustainedThroughputTflops, which stayed separate because they are measured by " +
			"different PROTOCOLS on the same part; this is one protocol run in more places",
		Aggregation:  AggMin,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"algBandwidthGBs": {
		Name: "algBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description: "NCCL algorithm bandwidth: message size over collective time, with no scaling for the " +
			"communication pattern; unlike busBandwidthGBs it is not comparable across collectives or rank " +
			"counts on its own — busBandwidthGBs is. Shares its name across scopes and collectives for the same " +
			"reason busBandwidthGBs does; see that entry",
		Aggregation:  AggMin,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"minBusBandwidthGBs": {
		Name: "minBusBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description: "the WORST batch of a collective soak (BURNIN_NCCL_MODE=soak): bus bandwidth at the largest " +
			"message size, repeated until the duration is spent, by the same formula as busBandwidthGBs. The " +
			"figure a soak is accepted on: busBandwidthGBs is the sweep's peak, taken in the first seconds, and a " +
			"link that sags once it is warm passes a peak gate and fails this one — the reason fabric-soak gates " +
			"minBandwidthGbps rather than its mean. Absent outside soak mode, so a gate on it fails closed on a " +
			"run that never soaked",
		Aggregation:  AggMin,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ranks": {
		Name: "ranks", Unit: UnitNone,
		Description:  "how many ranks joined this collective. At Node scope this is the device count ncclCommInitAll actually used, printed so a fleet reading busBandwidthGBs from an intra-node run can tell an 8-GPU result from a 2-GPU one without cross-referencing the node's inventory. Evidence, not a gate: whether the count is what a profile expects is a plan-time or topology question, not this metric's job",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Memory copy and stress bandwidth ----------------------------------
	"hostToDeviceBandwidthGBs": {
		Name: "hostToDeviceBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:  "measured copy bandwidth from host memory into device memory; bounded by the host link (PCIe, or C2C on a coherent part)",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"deviceToHostBandwidthGBs": {
		Name: "deviceToHostBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:  "measured copy bandwidth from device memory back to host memory; asymmetry with hostToDeviceBandwidthGBs is normal and is why the two directions are separate metrics",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"peerReadBandwidthGBs": {
		Name: "peerReadBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:       "worst cell of the all-pairs GPU-to-GPU READ bandwidth matrix, over NVLink, xGMI or a PCIe switch. The MINIMUM rather than the mean because a fabric is as good as its worst link, and a mean over the matrix hides the single degraded lane this measurement exists to find. Unmeasurable (n/a) on a node with one accelerator, or with no peer path between them",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"peerReadBandwidthMaxGBs": {
		Name: "peerReadBandwidthMaxGBs", Unit: UnitGigabytesPerSecond,
		Description:  "best cell of the same matrix. Evidence, not acceptance: its distance from peerReadBandwidthGBs is what makes ONE degraded link visible as a spread rather than as a slightly lower average",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"peerWriteBandwidthGBs": {
		Name: "peerWriteBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:       "worst cell of the all-pairs GPU-to-GPU WRITE bandwidth matrix. Reported separately from the read direction because a link can degrade asymmetrically and averaging the two would hide it",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"peerWriteBandwidthMaxGBs": {
		Name: "peerWriteBandwidthMaxGBs", Unit: UnitGigabytesPerSecond,
		Description:  "best cell of the write matrix. Evidence, for the same reason as the read direction",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"peerLatencyMaxUs": {
		Name: "peerLatencyMaxUs", Unit: UnitMicroseconds,
		Description:       "worst cell of the all-pairs small peer-copy latency matrix, each cell the median issue-to-completion time of a 64-byte hipMemcpyPeer. It is the runtime's copy latency as an application sees it (API, queue and link together), not a wire latency, so it is evidence: a cell an order of magnitude above its neighbours is a path that went the long way. Unmeasurable (n/a) under the same conditions as peerReadBandwidthGBs",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseEvidence,
		MayBeUnmeasurable: true,
	},
	"peerLinkFloorGBs": {
		Name: "peerLinkFloorGBs", Unit: UnitGigabytesPerSecond,
		Description:       "the per-direction floor the ROCm memory-bw runner held each direct XGMI link to: half of one direction of one link's datasheet rate. PREDICTED from a datasheet, never measured, and recorded so a reader can see which bar a link failed. Unmeasurable (n/a) when no link had a floor established (an uncatalogued part, a partitioned part, or no direct XGMI link)",
		Aggregation:       AggLast,
		ThresholdUse:      ThresholdUseEvidence,
		MayBeUnmeasurable: true,
	},
	"peerLinksBelowFloor": {
		Name: "peerLinksBelowFloor", Unit: UnitNone,
		Description:  "count of link directions in the peer matrix whose worst pass fell under peerLinkFloorGBs; any nonzero count is already a runner Fail. Evidence: the gate is the runner's own, and the count says how many links it covered",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"xgmiLinksUnjudged": {
		Name: "xgmiLinksUnjudged", Unit: UnitNone,
		Description:       "count of ordered pairs in the ROCm peer matrix whose XGMI topology sysfs stated for one device only, so the pair may be a link but could not be judged against its per-link floor; any nonzero count already settles the runner Error. Evidence: the gate is the runner's own. Unmeasurable (n/a) when no device exposed an XGMI topology at all, where links are identified by HIP ordinal and judged by the runtime link type alone",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseEvidence,
		MayBeUnmeasurable: true,
	},
	"deviceToDeviceBandwidthGBs": {
		Name: "deviceToDeviceBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:  "on-device copy bandwidth, device memory to device memory; bounded by the memory subsystem rather than by the host link",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hostToDeviceBandwidthGBsByDevice": {
		Name: "hostToDeviceBandwidthGBsByDevice", Unit: UnitNone,
		Description:  "per-GPU host-to-device copy bandwidth in GB/s, as index:value pairs joined by commas in CUDA device order (each GPU column's minimum across CPU/NUMA rows from nvbandwidth host_to_device_memcpy_ce). Omitted when nvbandwidth produced no per-GPU column table; never inferred from node-level aggregates. Evidence, not a scalar threshold target",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"deviceToHostBandwidthGBsByDevice": {
		Name: "deviceToHostBandwidthGBsByDevice", Unit: UnitNone,
		Description:  "per-GPU device-to-host copy bandwidth in GB/s, as index:value pairs joined by commas in CUDA device order (each GPU column's minimum across CPU/NUMA rows from nvbandwidth device_to_host_memcpy_ce). Omitted when nvbandwidth produced no per-GPU column table; never inferred from node-level aggregates. Evidence, not a scalar threshold target",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"deviceToDeviceBandwidthGBsByDevice": {
		Name: "deviceToDeviceBandwidthGBsByDevice", Unit: UnitNone,
		Description:  "per-GPU on-device copy bandwidth in GB/s, as index:value pairs joined by commas in CUDA device order (each GPU column's figure from nvbandwidth device_local_copy). Omitted when nvbandwidth produced no per-GPU column table; never inferred from node-level aggregates. Evidence, not a scalar threshold target",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"peerReadBandwidthGBsByDevice": {
		Name: "peerReadBandwidthGBsByDevice", Unit: UnitNone,
		Description:       "per-GPU best peer-read link in GB/s, as index:value pairs joined by commas in CUDA device order: each GPU's highest off-diagonal cell across its own row and column of nvbandwidth device_to_device_memcpy_read_ce, i.e. the fastest copy it made with any peer. A peer copy is capped by its narrower end, so a GPU whose own link is degraded is low here while healthy GPUs keep a healthy peer; the worst cell would mark every GPU that shares a link with the bad one. A link bad between two healthy GPUs is not attributed to either (the node-level minimum catches it). Unmeasurable (n/a) on a single-GPU node, on a two-GPU node (one link, no end to attribute it to), or when nvbandwidth waives peer access; omitted when the matrix could not be parsed as square with rows 0..N-1. Evidence, not a scalar threshold target",
		Aggregation:       AggLast,
		ThresholdUse:      ThresholdUseEvidence,
		MayBeUnmeasurable: true,
	},
	"peerWriteBandwidthGBsByDevice": {
		Name: "peerWriteBandwidthGBsByDevice", Unit: UnitNone,
		Description:       "per-GPU best peer-write link in GB/s, as index:value pairs joined by commas in CUDA device order: each GPU's highest off-diagonal cell across its own row and column of nvbandwidth device_to_device_memcpy_write_ce, i.e. the fastest copy it made with any peer. A peer copy is capped by its narrower end, so a GPU whose own link is degraded is low here while healthy GPUs keep a healthy peer; the worst cell would mark every GPU that shares a link with the bad one. A link bad between two healthy GPUs is not attributed to either (the node-level minimum catches it). Unmeasurable (n/a) on a single-GPU node, on a two-GPU node (one link, no end to attribute it to), or when nvbandwidth waives peer access; omitted when the matrix could not be parsed as square with rows 0..N-1. Evidence, not a scalar threshold target",
		Aggregation:       AggLast,
		ThresholdUse:      ThresholdUseEvidence,
		MayBeUnmeasurable: true,
	},
	"memoryBandwidthGBs": {
		Name: "memoryBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:  "sustained device memory bandwidth achieved over the whole measurement window, not a peak sample",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"readBandwidthMBs": {
		Name: "readBandwidthMBs", Unit: UnitMegabytesPerSecond,
		Description:  "sustained read throughput reported by the host memory stress tool",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"writeBandwidthMBs": {
		Name: "writeBandwidthMBs", Unit: UnitMegabytesPerSecond,
		Description:  "sustained write throughput reported by the host memory stress tool",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},

	// --- Latency and duration ----------------------------------------------
	"latencyUs": {
		Name: "latencyUs", Unit: UnitMicroseconds,
		Description:  "round-trip latency",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"minLatencyUs": {
		Name: "minLatencyUs", Unit: UnitMicroseconds,
		Description:  "the fastest single round trip observed. It is the link's floor — what the fabric can do with nothing in the way — and it is EVIDENCE rather than acceptance, because a gate on the best sample any run happened to catch says nothing about what the fabric delivers under load",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"maxLatencyUs": {
		Name: "maxLatencyUs", Unit: UnitMicroseconds,
		Description:  "the slowest single round trip observed. A single outlier is normal on a shared fabric — a scheduler tick, an interrupt — so this is evidence that qualifies p99LatencyUs rather than a gate of its own; a fleet gating on one worst sample fails healthy links on noise",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"p99LatencyUs": {
		Name: "p99LatencyUs", Unit: UnitMicroseconds,
		Description:  "99th-percentile round-trip latency: the number a collective actually runs at. A collective proceeds at the speed of its slowest participant on EVERY iteration, so a link with a healthy mean and a p99 an order of magnitude worse degrades every job on the fleet while passing a bandwidth gate outright. This is the acceptance-grade latency figure; latencyUs is the mean and is not",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"tcpRttUs": {
		Name: "tcpRttUs", Unit: UnitMicroseconds,
		Description:  "mean smoothed round-trip time the sender's TCP stack observed during the test. A path property rather than a fabric one — it includes host stack and scheduling — so it is a useful ceiling gate and a poor floor",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"messageRateMpps": {
		Name: "messageRateMpps", Unit: UnitNone,
		Description:  "millions of messages per second the link sustained — a SEPARATE finding from bandwidth rather than a restatement of it. A link can carry its rated bytes while delivering far fewer messages per second than its class, which bandwidth cannot see and a collective feels immediately, because a collective is many small messages rather than one large one",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ioLatencyUs": {
		Name: "ioLatencyUs", Unit: UnitMicroseconds,
		Description:  "mean per-operation latency of the test's read/write loop; distinct from latencyUs, which is a network round trip",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"elapsedS": {
		Name: "elapsedS", Unit: UnitSeconds,
		Description:  "wall-clock seconds the test body ran, excluding image pull and container start; a soak that exits early has not proven what its duration claims",
		Aggregation:  AggSum,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"durationRequestedS": {
		Name: "durationRequestedS", Unit: UnitSeconds,
		Description:  "the duration the runner was ASKED for (BURNIN_DURATION_SECONDS), echoed back before any clamping; it is an input read back, not a measurement, and elapsedS is the one that says what actually happened",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"maxLoadGapS": {
		Name: "maxLoadGapS", Unit: UnitSeconds,
		Description:  "the longest time a segmented soak left the part WITHOUT load between one attempt finishing and the next starting — an outage, a drain, a slow reschedule; published by the operator from its own record of the soak, not measured by the runner, so a profile can refuse a soak that passed with a hole in it",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"loadDutyPct": {
		Name: "loadDutyPct", Unit: UnitPercent,
		Description:  "the share of a segmented soak's wall-clock time, since its first segment started, that a runner pod was actually loading the part; published by the operator, and Last rather than Min because it is recomputed over the whole soak each time and can recover",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"warmupS": {
		Name: "warmupS", Unit: UnitSeconds,
		Description:  "seconds of load applied before sampling began, so an unwarmed part's legitimately idle clocks are not sampled; a probe's own schedule, not a property of the part",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"loadRampS": {
		Name: "loadRampS", Unit: UnitSeconds,
		Description:  "seconds a soak runner spent bringing each device up to full load in steps (BURNIN_LOAD_RAMP_SECONDS, after any shortening to half the device window), #761. The ramp is inside the window and counted as warm-up: nothing is sampled during it. Omitted when there was no ramp",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"loadRampSteps": {
		Name: "loadRampSteps", Unit: UnitNone,
		Description:  "how many equal steps the load ramp took (BURNIN_LOAD_RAMP_STEPS); see loadRampS. Omitted when there was no ramp",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"sampleWindowS": {
		Name: "sampleWindowS", Unit: UnitSeconds,
		Description:  "seconds of the run during which measurements were taken (elapsedS minus warmupS); it bounds how much evidence the other metrics rest on rather than saying anything about the hardware",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Thermal, power and clocks -----------------------------------------
	"gpuTempC": {
		Name: "gpuTempC", Unit: UnitCelsius,
		Description:  "peak GPU temperature observed during the test",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"meanTempUnderLoadC": {
		Name: "meanTempUnderLoadC", Unit: UnitCelsius,
		Description:  "GPU temperature averaged across the load window; distinct from gpuTempC, which is the peak — a part that runs hot throughout and one that spikes once are different findings and must not share a name",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"tempJunctionMaxC": {
		Name: "tempJunctionMaxC", Unit: UnitCelsius,
		Description:  "peak junction (hotspot) temperature observed, from the amdgpu hwmon sensor labelled junction; the sensor to watch on Instinct parts, where the edge sensor is often absent. Distinct from gpuTempC, which is the edge reading",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"tempMemMaxC": {
		Name: "tempMemMaxC", Unit: UnitCelsius,
		Description:  "peak memory (HBM) temperature observed, from the amdgpu hwmon sensor labelled mem",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// AMD gpu_metrics telemetry, hwmon fan and DPM fabric/SoC clocks (#663).
	// Evidence: they explain a thermal or clock verdict and do not decide one.
	// Which gpu_metrics table carries which field, and its stated unit, is in
	// runners/common/amd_health.h.
	"tempVrMaxC": {
		Name: "tempVrMaxC", Unit: UnitCelsius,
		Description:  "peak voltage-regulator temperature, the hottest VR sensor the amdgpu gpu_metrics table reports (temperature_vrsoc, and on the attribute-stream tables every VR_TEMP_* rail); absent on tables whose header states no unit",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"socketPowerMaxW": {
		Name: "socketPowerMaxW", Unit: UnitWatts,
		Description:  "peak socket power the amdgpu gpu_metrics table reports (curr_socket_power, or average_socket_power on the APU tables); the SMU's own figure, beside the hwmon power reading",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gfxPowerMaxW": {
		Name: "gfxPowerMaxW", Unit: UnitWatts,
		Description:  "peak graphics-rail power from the amdgpu gpu_metrics table (average_gfx_power); only the APU tables carry it",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"socPowerMaxW": {
		Name: "socPowerMaxW", Unit: UnitWatts,
		Description:  "peak SoC-rail power from the amdgpu gpu_metrics table (average_soc_power); only the v2 APU table carries it",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuPowerMaxW": {
		Name: "cpuPowerMaxW", Unit: UnitWatts,
		Description:  "peak CPU-core power from the amdgpu gpu_metrics table (average_cpu_power, or average_all_core_power on the v3 table); only the APU tables carry it",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fclkMinMHz": {
		Name: "fclkMinMHz", Unit: UnitMegahertz,
		Description:  "lowest active data-fabric clock level sampled under load, from amdgpu pp_dpm_fclk's active-level marker",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fclkRatedMHz": {
		Name: "fclkRatedMHz", Unit: UnitMegahertz,
		Description:  "top level of the data-fabric clock ladder amdgpu pp_dpm_fclk lists; the ceiling fclkMinMHz is read against",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"socclkMinMHz": {
		Name: "socclkMinMHz", Unit: UnitMegahertz,
		Description:  "lowest active SoC clock level sampled under load, from amdgpu pp_dpm_socclk's active-level marker",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"socclkRatedMHz": {
		Name: "socclkRatedMHz", Unit: UnitMegahertz,
		Description:  "top level of the SoC clock ladder amdgpu pp_dpm_socclk lists; the ceiling socclkMinMHz is read against",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tempAtMinClockC": {
		Name: "tempAtMinClockC", Unit: UnitCelsius,
		Description:  "the temperature recorded at the sample where the SM clock was lowest; it exists to attribute a clock shortfall to heat or to a power-delivery wedge, and its value depends on which single sample happened to be the minimum — so it explains a verdict rather than deciding one",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"thermalTempThresholdC": {
		Name: "thermalTempThresholdC", Unit: UnitCelsius,
		Description:  "the temperature at or above which the runner will attribute a clock shortfall to heat; a configured input echoed back so a verdict can be audited against the threshold that produced it, not a reading",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"powerDrawW": {
		Name: "powerDrawW", Unit: UnitWatts,
		Description:  "peak board power draw observed during the test",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"meanPowerW": {
		Name: "meanPowerW", Unit: UnitWatts,
		Description:  "board power averaged across the load window; the floor form is the useful gate, because a part that draws far LESS than its budget under full load is the power-delivery wedge signature rather than a well-behaved one",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"enforcedPowerLimitW": {
		Name: "enforcedPowerLimitW", Unit: UnitWatts,
		Description:  "the power limit the driver is currently enforcing on the board — on GB10 this is the negotiated USB-C Power-Delivery contract made visible, and a degraded supply or cable shows up here well below the board's default; absolute and therefore SKU-specific, so a fleet-wide gate belongs on powerLimitRatioPct",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"defaultPowerLimitW": {
		Name: "defaultPowerLimitW", Unit: UnitWatts,
		Description:  "the board's nameplate default power limit, read back from the driver so powerLimitRatioPct can be audited against its denominator; a nameplate constant identifies the SKU rather than its health, so gating on it fails a heterogeneous fleet for no hardware reason",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"powerLimitRatioPct": {
		Name: "powerLimitRatioPct", Unit: UnitPercent,
		Description:  "enforcedPowerLimitW as a percentage of defaultPowerLimitW: the SKU-portable form of 'is this board allowed its full power budget?', and well under 100 is the power-delivery wedge. NOTE it is omitted entirely on a part whose driver does not expose both limits (GB10 reports power.limit as [N/A], which the runner records in nvmlUnsupported), and an omitted metric fails its threshold closed — so a gate on this must be scoped to parts known to answer",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"thermalMarginC": {
		Name: "thermalMarginC", Unit: UnitCelsius,
		Description:  "degrees below the temperature at which the DEVICE ITSELF says it slows down or trips (NVML's slowdown threshold; amdgpu's hwmon tempN_crit), smallest across the node's devices. Needs no per-SKU figure, so it gates a part nobody has measured: a floor on it is 'not already at its own limit'. n/a where the driver does not expose the threshold (a positive claim, so gate it RequiredIfMeasurable); omitted where it could not be read",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieLinkWidthDeficit": {
		Name: "pcieLinkWidthDeficit", Unit: UnitNone,
		Description:  "lanes by which the host link is narrower than the maximum width the device itself reports, worst device on the node. Zero is a link trained to its maximum; a card that trained x8 in an x16 slot reads 8 while every compute test still passes. A count, so Equal 0 is exact. n/a where the platform exposes no link (gate it RequiredIfMeasurable); omitted where it could not be read",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieLinkGenDeficit": {
		Name: "pcieLinkGenDeficit", Unit: UnitNone,
		Description:  "generations (or, for a sysfs reading, GT/s) by which the host link runs below the device's reported maximum, worst device. Evidence rather than acceptance: PCIe power management retrains an IDLE link to a lower generation, so a passive read on a healthy idle node is routinely non-zero, and a gate on it fails healthy hardware. Useful when read under load",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"sustainedClockPct": {
		Name: "sustainedClockPct", Unit: UnitPercent,
		Description:  "achieved SM clock as a percentage of the part's rated boost clock, averaged over the load window; the SKU-portable form of smClockMHz. n/a from clockprobe on an AMD APU whose shared package power the CPU was contending (powerSharedSuspected), where the clock reflects power arbitration rather than the part; that run is an Error and is retried",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"smClockMHz": {
		Name: "smClockMHz", Unit: UnitMegahertz,
		Description:  "SM core clock sustained under load; absolute and therefore SKU-specific, which is why a fleet-wide gate belongs on sustainedClockPct",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"memClockMHz": {
		Name: "memClockMHz", Unit: UnitMegahertz,
		Description:  "device memory clock sustained under load",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ratedBoostClockMHz": {
		Name: "ratedBoostClockMHz", Unit: UnitMegahertz,
		Description:  "the part's nameplate boost clock, read back from the driver so sustainedClockPct can be audited against its denominator; a nameplate constant identifies the SKU rather than its health, so gating on it fails a heterogeneous fleet for no hardware reason",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"ratedMemClockMHz": {
		Name: "ratedMemClockMHz", Unit: UnitMegahertz,
		Description:  "the part's nameplate memory clock, read back from the driver (nvmlDeviceGetMaxClockInfo, NVML_CLOCK_MEM) so memClockPct can be audited against its denominator — the same role ratedBoostClockMHz plays for sustainedClockPct (on AMD, the top level of pp_dpm_mclk); a nameplate constant identifies the SKU rather than its health, so gating on it fails a heterogeneous fleet for no hardware reason. n/a where the part has no memory clock to rate; never fabricated, and a read that fails for any other reason is a runner Error, not an omission",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"minSmClockPct": {
		Name: "minSmClockPct", Unit: UnitPercent,
		Description:  "the LOWEST single SM-clock sample of the load window, as a percentage of rated boost; a floor on it asserts the part never dropped out, which sustainedClockPct's average can hide. It is a single sample, so it moves on one transient dip — calibrate it against measured fleet behaviour rather than against a spec sheet. n/a, as sustainedClockPct is, on an AMD APU whose shared package power the CPU was contending",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"maxSmClockPct": {
		Name: "maxSmClockPct", Unit: UnitPercent,
		Description:  "the HIGHEST single SM-clock sample of the load window, as a percentage of rated boost, recorded so the spread around sustainedClockPct is visible; it is not an acceptance figure, because a wedged part that boosts for one sample and collapses satisfies a floor on it while failing the sustained behaviour this measurement exists to judge",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"memClockPct": {
		Name: "memClockPct", Unit: UnitPercent,
		Description:  "device memory clock sustained under load, as a percentage of the part's rated memory clock (ratedMemClockMHz), the worst device's on a multi-device node — the memory-domain analog of sustainedClockPct, and the floor a memory-side clock pin is gated on (issue #301). Gateable, but this project ships NO default threshold: nobody has yet watched a wedged part's memory clock and confirmed whether it moves, so measure your fleet's healthy value before pinning one (docs/thresholds.md). n/a where the part has no memory clock to rate (NVML answers NOT_SUPPORTED, as on GB10's unified memory; no pp_dpm_mclk on an AMD part), so gate it RequiredIfMeasurable on a mixed fleet; a rated memory clock that cannot be read is a runner Error, and an achieved one that was never sampled is omitted and fails the gate",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"powerLimitCatalogPct": {
		Name: "powerLimitCatalogPct", Unit: UnitPercent,
		Description:  "enforcedPowerLimitW as a percentage of the default power limit the hardware catalog (pkg/hwcatalog) records for this PCI device ID — the check that a 600 W card is not quietly capped at 300 W, which powerLimitRatioPct cannot make where the driver reports no default. The runner itself fails the device below CLOCKPROBE_MIN_SPEC_PCT (default 95). n/a when the catalog has no default for this part (most parts: datasheets give only a maximum); omitted when the PCI ID or the enforced limit could not be read",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"smClockCatalogPct": {
		Name: "smClockCatalogPct", Unit: UnitPercent,
		Description:  "ratedBoostClockMHz — the maximum SM clock the driver reports — as a percentage of the maximum SM clock the hardware catalog records for this PCI device ID. It checks the identity and configuration of the part, not its behaviour under load (that is sustainedClockPct); well under 100 means the driver describes a slower part than the one the node is meant to have. n/a when the catalog has no value for this part; omitted when it could not be read",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"memClockCatalogPct": {
		Name: "memClockCatalogPct", Unit: UnitPercent,
		Description:  "ratedMemClockMHz — the maximum memory clock the driver reports — as a percentage of the maximum memory clock the hardware catalog records for this PCI device ID. Like smClockCatalogPct it checks what the part is, not what it sustained under load, which is memClockPct (#301). n/a when the catalog has no value for this part; omitted when it could not be read",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"smAppClockDefaultPct": {
		Name: "smAppClockDefaultPct", Unit: UnitPercent,
		Description:  "the SM applications clock currently set on the device (nvmlDeviceGetApplicationsClock) as a percentage of its default (nvmlDeviceGetDefaultApplicationsClock): below 100 means an operator or a tool lowered the clock ceiling. It needs no catalog entry, so it covers every part. Those two NVML calls are deprecated since NVML 13.0, so it is omitted — never fabricated — where the driver lacks them or does not answer. The runner fails a device below CLOCKPROBE_MIN_SPEC_PCT (default 95)",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"memAppClockDefaultPct": {
		Name: "memAppClockDefaultPct", Unit: UnitPercent,
		Description:  "the memory applications clock currently set on the device as a percentage of its default; the memory-domain analog of smAppClockDefaultPct, with the same deprecation and omission rules. A configured ceiling, not a sustained measurement; memClockPct is the sustained one (#301)",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// Run configuration and build facts a runner prints before it looks for a
	// device: inputs echoed back, never measurements of the part. Each is
	// Evidence so a run that found no device may carry it.
	"sampleIntervalMs": {
		Name: "sampleIntervalMs", Unit: UnitMilliseconds,
		Description:  "the telemetry sampling cadence the runner was configured with (after clamping), echoed back; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"progressIntervalS": {
		Name: "progressIntervalS", Unit: UnitSeconds,
		Description:  "how often a soak prints a progress snapshot, as configured (after clamping); a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"soakMemoryFraction": {
		Name: "soakMemoryFraction", Unit: UnitNone,
		Description:  "the fraction of device memory a soak was configured to fill with operands (BURNIN_SOAK_MEMORY_FRACTION; 0, the default, means a single operand set); a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tempCeilingC": {
		Name: "tempCeilingC", Unit: UnitCelsius,
		Description:  "the edge-temperature ceiling thermal-soak judges the part against: from THERMAL_SOAK_MAX_TEMP_C, or the part class's default, echoed back so a verdict can be read against its bar; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tempCeilingClass": {
		Name: "tempCeilingClass", Unit: UnitNone,
		Description:  "the part class whose default temperature ceilings thermal-soak-rocm applied (\"none\" when no visible device matched a class); a label for tempCeilingC",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tempCeilingSource": {
		Name: "tempCeilingSource", Unit: UnitNone,
		Description:  "where tempCeilingC came from: \"env\" (THERMAL_SOAK_MAX_TEMP_C), \"class\" (the part class's default) or \"fallback\" (no class matched); a label for tempCeilingC",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"swingOnSeconds": {
		Name: "swingOnSeconds", Unit: UnitNone,
		Description:  "the on-phase length of each power-swing cycle, in seconds, as configured; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"swingOffSeconds": {
		Name: "swingOffSeconds", Unit: UnitNone,
		Description:  "the off-phase length of each power-swing cycle, in seconds, as configured; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"swingRampWindowS": {
		Name: "swingRampWindowS", Unit: UnitSeconds,
		Description:  "how long after each power-swing ramp starts counts as post-ramp (BURNIN_POWER_SWING_RAMP_WINDOW_S, after clamping), echoed back; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"bufferMib": {
		Name: "bufferMib", Unit: UnitNone,
		Description:  "the per-buffer size, in MiB, memory-bw-rocm was configured to copy; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"copyPasses": {
		Name: "copyPasses", Unit: UnitNone,
		Description:  "how many copy passes memory-bw-rocm was configured to time per direction; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"transferSizeBytes": {
		Name: "transferSizeBytes", Unit: UnitNone,
		Description:  "the bytes moved per timed copy, as configured; a configured input that makes bandwidth figures comparable, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"m": {
		Name: "m", Unit: UnitNone,
		Description:  "the M dimension of compute-smoke's fixed self-check GEMM, compiled into the image; a build fact, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"n": {
		Name: "n", Unit: UnitNone,
		Description:  "the N dimension of compute-smoke's fixed self-check GEMM, compiled into the image; a build fact, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"k": {
		Name: "k", Unit: UnitNone,
		Description:  "the K dimension of compute-smoke's fixed self-check GEMM, compiled into the image; a build fact, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"builtGfxTargets": {
		Name: "builtGfxTargets", Unit: UnitNone,
		Description:  "the gfx targets this ROCm runner IMAGE was compiled for (\"gfx90a gfx942\"), the ROCm analog of builtCudaArch; a property of the image, not of the part it landed on",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvbandwidthRef": {
		Name: "nvbandwidthRef", Unit: UnitNone,
		Description:  "the nvbandwidth git tag memory-bw's image was built from, the provenance of every number it publishes; a property of the image, not of the part",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"clockFloorPct": {
		Name: "clockFloorPct", Unit: UnitPercent,
		Description:  "the sustained-clock floor the runner was configured with, echoed back so a verdict can be read against the bar it was judged by; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"thermalClockFloorPct": {
		Name: "thermalClockFloorPct", Unit: UnitPercent,
		Description:  "the more lenient sustained-clock floor the runner applies when a shortfall is positively attributed to heat, echoed back as configured; a configured input, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"clockFloorAppliedPct": {
		Name: "clockFloorAppliedPct", Unit: UnitPercent,
		Description:  "which of the two configured floors this run actually judged against (see clockFloorBasis); it records the runner's own decision so a pass or fail can be reproduced, and gating on it would gate on the runner's configuration rather than on the part",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuUtilizationPct": {
		Name: "gpuUtilizationPct", Unit: UnitPercent,
		Description:  "device utilization averaged over the load window. It is the headline SYMPTOM of a clock wedge — it reads perfectly healthy while the clock does not — so it is published beside the clock to make that fault legible, not to be gated on: the runner already refuses to judge a run whose utilization shows the load never landed, and a threshold here would turn that same measurement artifact into a hardware verdict",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"memUtilizationPct": {
		Name: "memUtilizationPct", Unit: UnitPercent,
		Description:  "device memory-controller utilization averaged over the load window; for a deliberately register-resident load it is expected to be near zero, so its value describes the probe's own load shape rather than the part",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Compute throughput -------------------------------------------------
	"throughputTflops": {
		Name: "throughputTflops", Unit: UnitTeraflops,
		Description:  "achieved throughput; for compute-smoke this is a single unwarmed launch — a liveness signal, not a benchmark, and not safe to threshold on",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"sustainedThroughputTflops": {
		Name: "sustainedThroughputTflops", Unit: UnitTeraflops,
		Description:  "throughput averaged across a sustained burn, after the part has reached its steady thermal and clock state; unlike throughputTflops this is a benchmark figure and may be thresholded",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"sustainedFmaThroughputTflops": {
		Name: "sustainedFmaThroughputTflops", Unit: UnitTeraflops,
		Description:  "throughput of a register-resident FP32 FMA chain sustained across the load window — no memory traffic, so it moves in lockstep with the achieved clock and is an independent cross-check on it. It is DELIBERATELY not sustainedThroughputTflops: that name belongs to a dense GEMM burn, the two differ by a large factor on the same healthy part, and sharing a name would silently condemn every node a gate calibrated on the other one touched",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"peakFmaThroughputTflops": {
		Name: "peakFmaThroughputTflops", Unit: UnitTeraflops,
		Description:  "the best single measurement window of the same FMA load, published so throughputConsistencyPct can be audited against its denominator; as the best window rather than the sustained one it is the figure a collapsing part still satisfies, which is why the consistency ratio and not this is the gate",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"throughputConsistencyPct": {
		Name: "throughputConsistencyPct", Unit: UnitPercent,
		Description:  "sustainedFmaThroughputTflops as a percentage of peakFmaThroughputTflops: a part that starts fast and collapses mid-window scores low here even when its mean clock still clears every floor, which is the case an average is blind to",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},

	// --- GEMM sweep (gemm-sweep) --------------------------------------------
	//
	// One kind, one execution per precision, selected by the `precision` variant
	// axis. Thresholds are per variant: an FP4 throughput floor and an FP64
	// floor are different numbers about different silicon.
	"achievedTflops": {
		Name: "achievedTflops", Unit: UnitTeraflops,
		Description: "sustained GEMM throughput at the precision this execution ran, in TFLOP/s. " +
			"Compare it only against a floor written for the SAME precision — tensor-core and " +
			"CUDA-core paths differ by more than an order of magnitude and a single floor across " +
			"them means nothing",
		// A FLOOR takes Min: the worst window describes the part. A run that
		// held 700 TFLOP/s for eleven minutes and 90 for one is a part that
		// dropped to 90, and averaging certifies the drop away.
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"wallTflops": {
		Name: "wallTflops", Unit: UnitTeraflops,
		Description: "GEMM throughput over the whole timed loop — device-side verification included — in TFLOP/s. " +
			"achievedTflops is the same work over kernel time alone; the pair separates what the silicon " +
			"delivers while computing from what the part sustained as a load, and kernelDutyPct is their ratio",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kernelDutyPct": {
		Name: "kernelDutyPct", Unit: UnitPercent,
		Description: "GEMM kernel time as a percentage of the timed loop's wall time. Low means the figure " +
			"achievedTflops reports was earned in a minority of the window and says little about sustained load",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"maxRelativeError": {
		Name: "maxRelativeError", Unit: UnitNone,
		Description: "the largest relative deviation between the device result and the host reference " +
			"over the whole output. Dimensionless. What counts as acceptable is PRECISION-SPECIFIC — " +
			"an FP4 tolerance applied to FP64 would accept a broken part, and an FP64 tolerance " +
			"applied to FP4 would condemn a working one",
		// The WORST deviation describes the part, so segments take Max.
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gemmPrecision": {
		Name: "gemmPrecision", Unit: UnitNone,
		Description: "which precision this execution actually ran (fp4, fp8, bf16, tf32, fp64). " +
			"A LABEL: it is echoed so a stored result is self-describing, and it is what makes a " +
			"sweep's cells distinguishable long after the profile that produced them was edited",
		// Last: the label of the most recent segment. Summing a word is
		// meaningless, and so is taking its minimum.
		Aggregation: AggLast,
		// Evidence, not Acceptance. Its values are WORDS, and a threshold is
		// compared as a float64 — so a gate on it would fail closed on every
		// node forever while reading as a hardware verdict.
		ThresholdUse: ThresholdUseEvidence,
	},
	"gemmShape": {
		Name: "gemmShape", Unit: UnitNone,
		Description: "the M x N x K the sweep ran, e.g. \"8192x8192x8192\". A LABEL, and the thing " +
			"that makes a throughput number comparable: two TFLOP/s figures from different shapes " +
			"are not the same measurement",
		Aggregation: AggLast,
		// Evidence for the same reason as gemmPrecision: "8192x8192x8192" is
		// not a number, and a gate on it can never be satisfied.
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Correctness counters -----------------------------------------------
	"maxAbsError": {
		Name: "maxAbsError", Unit: UnitNone,
		Description:  "largest absolute difference between a GEMM cell and its reference. Evidence beside maxRelativeError, which is the gateable form: an absolute error means nothing without the magnitude it is relative to, and maxAbsRef carries that",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"maxAbsRef": {
		Name: "maxAbsRef", Unit: UnitNone,
		Description:  "largest absolute value in the reference matrix, the denominator maxRelativeError is taken against. Recorded so a stored result can be re-derived rather than trusted",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"totalKernelMs": {
		Name: "totalKernelMs", Unit: UnitMilliseconds,
		Description:  "summed device time across the measured GEMM launches. The denominator achievedTflops was computed from, kept so the throughput figure can be checked rather than believed",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nonfiniteCount": {
		Name: "nonfiniteCount", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of NaN or Inf values in a kernel's output",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"miscompares": {
		Name: "miscompares", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of computed values that did not match the reference — a wrong answer from hardware that reported success",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"sdcDetections": {
		Name: "sdcDetections", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of distinct silent-data-corruption incidents; miscompares counts every mismatched value, so one corrupted region can produce many miscompares and a single detection",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},

	// --- Hardware fault counters --------------------------------------------
	//
	// eccErrors and eccUncorrectedLifetime are TWO measurands, and they used
	// to share the first name (#628). The soak family (thermal-soak, gpu-burn,
	// power-swing) differences NVML's volatile corrected + uncorrected
	// counters across its own load window and prints the delta; host-health
	// reads NVML's (or amdgpu's) uncorrected aggregate since the counter was
	// last reset. One is a count of what happened during THIS window and sums
	// across a segmented soak's windows; the other is the part's history and
	// must never be summed — so they cannot share an Aggregation, and a name
	// that cannot share an Aggregation cannot share a meaning either.
	"eccErrors": {
		Name: "eccErrors", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of ECC errors, corrected PLUS uncorrected (eccCorrected + eccUncorrected), that occurred during the test's own load window — the difference of the device's volatile counters across the window, summed over every device measured. A per-window DELTA: a segmented soak sums its windows. The lifetime uncorrected total host-health reads is eccUncorrectedLifetime, not this",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
		// NOT MayBeUnmeasurable, deliberately: unlike the spreads and the peer
		// bandwidths, this is n/a only on SOME SKUs (GB10's unified LPDDR5X has
		// no ECC subsystem at all — see the runner's n/a sentinel), not on
		// every single-device node. A fleet whose parts all have ECC legitimately
		// writes `eccErrors Equal 0` with the default Required applicability,
		// and that gate is exactly right for them — flagging it here would be
		// noise on the common case rather than advice about a real trap (#405).
	},
	// The two halves of eccErrors, so a profile can decide which one it gates:
	// corrected errors are ECC doing its job and are expected at a low rate on
	// healthy HBM; an uncorrected one is data the part could not protect.
	"eccCorrected": {
		Name: "eccCorrected", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of CORRECTED ECC errors that occurred during the test's own load window — the difference of the device's volatile corrected counter across the window, summed over every device measured. A per-window DELTA: a segmented soak sums its windows. eccErrors is this plus eccUncorrected",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"eccUncorrected": {
		Name: "eccUncorrected", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of UNCORRECTED ECC errors that occurred during the test's own load window — the difference of the device's volatile uncorrected counter across the window, summed over every device measured. A per-window DELTA: a segmented soak sums its windows. The part's lifetime uncorrected total is eccUncorrectedLifetime, not this",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"eccUncorrectedLifetime": {
		Name: "eccUncorrectedLifetime", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of UNCORRECTED ECC errors the device has accumulated since its counter was last reset (NVML's aggregate, or amdgpu's ue count), summed over every GPU on the node — the part's history, not this test's window. A LIFETIME total: a segmented soak keeps the last reading, because summing it would multiply the history by the number of windows. host-health reports it; what used to arrive from host-health as eccErrors. The count of errors during a load window is eccErrors",
		Aggregation:  AggLast,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
		// NOT MayBeUnmeasurable, for eccErrors' reason just above: n/a only on
		// a part with no ECC subsystem, not on every single-device node.
	},
	// The window counts split by where on the die the error was (#952): the
	// DRAM array (HBM or GDDR) and on-die SRAM. nvmlDeviceGetMemoryErrorCounter
	// reports them on parts that split them, and a part that does not declares
	// them n/a. Subsets of eccCorrected/eccUncorrected, which are the gates;
	// these say which memory to look at.
	"eccCorrectedDram": {
		Name: "eccCorrectedDram", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of CORRECTED ECC errors in the device's DRAM (HBM or GDDR) during the test's own load window — the difference of NVML's volatile DRAM counter, summed over every device measured. A subset of eccCorrected; n/a on a part that does not split its counters by location",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"eccUncorrectedDram": {
		Name: "eccUncorrectedDram", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of UNCORRECTED ECC errors in the device's DRAM (HBM or GDDR) during the test's own load window — the difference of NVML's volatile DRAM counter, summed over every device measured. A subset of eccUncorrected; n/a on a part that does not split its counters by location",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"eccCorrectedSram": {
		Name: "eccCorrectedSram", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of CORRECTED ECC errors in the device's on-die SRAM during the test's own load window — the difference of NVML's volatile SRAM counter, summed over every device measured. A subset of eccCorrected; n/a on a part that does not split its counters by location",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"eccUncorrectedSram": {
		Name: "eccUncorrectedSram", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of UNCORRECTED ECC errors in the device's on-die SRAM during the test's own load window — the difference of NVML's volatile SRAM counter, summed over every device measured. A subset of eccUncorrected; n/a on a part that does not split its counters by location",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The corrected half of eccUncorrectedLifetime, and like it a LIFETIME
	// total (NVML's aggregate counter): Last across windows, never summed.
	"eccCorrectedLifetime": {
		Name: "eccCorrectedLifetime", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of CORRECTED ECC errors the device has accumulated since its counter was last reset (NVML's aggregate counter), summed over every GPU measured — the part's history, not this test's window. A LIFETIME total: a segmented run keeps the last reading. The count during a load window is eccCorrected",
		Aggregation:  AggLast,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"memoryErrors": {
		Name: "memoryErrors", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of hardware memory errors reported by the host memory stress tool (stressapptest hardware incidents); host memory, not device ECC",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The memory controller's own counters (EDAC, /sys/devices/system/edac/mc),
	// sampled before and after the memory stress. stressapptest sees only data
	// that came back wrong; a DIMM correcting a flood of single-bit errors passes
	// it, and these are the only witness. Both are omitted, never 0 and never
	// n/a, on a node with no EDAC controller (an empty EDAC directory cannot
	// tell non-ECC RAM from a driver that is not loaded) or whose counters
	// could not be compared. Not MayBeUnmeasurable: the fleets this is for
	// (EPYC, Xeon with ECC RAM) all report it, and a gate on a node that
	// cannot is exactly the one that should fail closed. host-health,
	// memory-stress and memory-retention emit them from one shared edac.go.
	"edacCeDelta": {
		Name: "edacCeDelta", Unit: UnitNone,
		Description:  "corrected memory errors counted by the host memory controllers (EDAC ce_count, summed over controllers) during the run; a rising count on one DIMM predates uncorrected errors, so it is the early warning stressapptest cannot give",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"edacUeDelta": {
		Name: "edacUeDelta", Unit: UnitNone,
		Description:  "uncorrected memory errors counted by the host memory controllers (EDAC ue_count, summed over controllers) during the run",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"edacControllers": {
		Name: "edacControllers", Unit: UnitNone,
		Description:  "number of EDAC memory controllers that were sampled; context for edacCeDelta and edacUeDelta, which cover only these",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// The worst single DIMM, from the per-DIMM EDAC counters
	// (mc<N>/dimm<M>/dimm_{ce,ue}_count). A summed count hides which slot is
	// failing and dilutes one bad DIMM across a whole host, so the
	// uncorrected gate and the corrected-rate ceiling are written per DIMM.
	// n/a when a readable EDAC driver publishes controller totals only;
	// omitted when there is no EDAC controller at all or the per-DIMM
	// counters could not be compared.
	"dimmUncorrectedDelta": {
		Name: "dimmUncorrectedDelta", Unit: UnitNone,
		Description: "largest growth of any one DIMM's uncorrected-error count (EDAC dimm_ue_count) during the run; gate Equal 0",
		// Sum over windows is an upper bound on any one DIMM's total, which
		// is the safe direction for an Equal 0 gate.
		Aggregation:  AggSum,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"dimmCorrectedPerHour": {
		Name: "dimmCorrectedPerHour", Unit: UnitNone,
		Description:  "largest corrected-error rate of any one DIMM during the run (EDAC dimm_ce_count growth per hour of the window between the two readings); a ceiling on it catches a DIMM correcting its way towards an uncorrected error",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"edacDimms": {
		Name: "edacDimms", Unit: UnitNone,
		Description:  "number of DIMMs whose EDAC counters were compared; context for dimmUncorrectedDelta and dimmCorrectedPerHour",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// memory-stress coverage. A pass over a sliver of the RAM says little about
	// the rest, and a pod limited to a few GiB used to come back clean on a
	// terabyte host. The runner refuses a run under its own floor; these are
	// what a profile can additionally gate. Min: the worst window describes the
	// node.
	"memoryCoveredPct": {
		Name: "memoryCoveredPct", Unit: UnitPercent,
		Description:  "the region memory-stress tested, as a percentage of the node's TOTAL RAM. Evidence: a node holding page cache or other pods legitimately tests less of its total; gate memoryAvailableCoveredPct instead",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"memoryAvailableCoveredPct": {
		Name: "memoryAvailableCoveredPct", Unit: UnitPercent,
		Description:  "the region memory-stress tested, as a percentage of MemAvailable when the run was sized. The runner itself refuses (Error, not judged) below BURNIN_MEMORY_MIN_COVERAGE_PCT, default 50; a profile may gate a higher floor",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},

	"memoryNumaNodes": {
		Name: "memoryNumaNodes", Unit: UnitNone,
		Description:  "NUMA nodes holding memory that memory-stress planned to cover; context for memoryNodesCovered",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"memoryNodesCovered": {
		Name: "memoryNodesCovered", Unit: UnitNone,
		Description:       "NUMA nodes whose share of the region memory-stress tested to completion, each bound to its own node. Gate it at the node count. Omitted (so a gate fails closed) when binding to nodes was not possible on a multi-node host; n/a only where the kernel exposes no NUMA topology",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"memoryNodeMinCoveredPct": {
		Name: "memoryNodeMinCoveredPct", Unit: UnitPercent,
		Description:       "the lowest, over every NUMA node, of the share of that node's free memory memory-stress tested; a node that did not complete counts as 0. Omitted when binding was not possible on a multi-node host; n/a only where the kernel exposes no NUMA topology",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"retentionNumaNodes": {
		Name: "retentionNumaNodes", Unit: UnitNone,
		Description:  "NUMA nodes holding memory that memory-retention planned to cover; context for retentionNodesCovered",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"retentionNodesCovered": {
		Name: "retentionNodesCovered", Unit: UnitNone,
		Description:       "NUMA nodes whose share of the region memory-retention held and verified to completion, each bound to its own node. Gate it at the node count. Omitted (so a gate fails closed) when binding to nodes was not possible on a multi-node host; n/a only where the kernel exposes no NUMA topology",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"retentionNodeMinCoveredPct": {
		Name: "retentionNodeMinCoveredPct", Unit: UnitPercent,
		Description:       "the lowest, over every NUMA node, of the share of that node's free memory memory-retention held and verified; a node that did not complete counts as 0. Omitted when binding was not possible on a multi-node host; n/a only where the kernel exposes no NUMA topology",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},

	// --- memory-retention -----------------------------------------------------
	//
	// The runner wrote every byte of the tested region itself and held it
	// untouched for the hold, so a byte reading back wrong IS memory
	// corruption — no calibration needed, unlike a runner reporting evidence
	// about a fault nobody has characterised yet. retentionBitFlips is
	// therefore Acceptance, on the same footing as miscompares.
	"retentionBitFlips": {
		Name: "retentionBitFlips", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of bits that read back wrong after being held untouched in host memory — a byte with two wrong bits counts as two, not one",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"retentionBytesFlipped": {
		Name: "retentionBytesFlipped", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of BYTES that contained at least one wrong bit — a coarser companion to retentionBitFlips, the way miscompares and sdcDetections answer different questions elsewhere in this project",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"retentionCoveredPct": {
		Name: "retentionCoveredPct", Unit: UnitPercent,
		Description:  "the region memory-retention held and verified, as a percentage of MemAvailable. On a large host the runner shrinks the auto-sized region so that fill and verify fit the duration, and this is how a reader sees how much of the RAM that left",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"retentionPatternsCompleted": {
		Name: "retentionPatternsCompleted", Unit: UnitNone,
		Description:  "count of fill/hold/verify pattern cycles that finished before the run ended or was interrupted — context for a Fail (found on a complete run or a real one cut short) and for an Error (interrupted with nothing found yet, which is unjudged, not clean)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// A LABEL — an offset is a position, not a magnitude — registered under
	// the same duty as every other first-party label metric in this file: an
	// unregistered name is assumed thresholdable, and a gate on a byte offset
	// would fail closed on every node whose offset happened to differ.
	"retentionFirstFlipOffset": {
		Name: "retentionFirstFlipOffset", Unit: UnitNone,
		Description:  "byte offset of the first bit flip found, within the tested region — diagnostic only; omitted when retentionBitFlips is 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Two more LABELS, same duty: a hex string ("0xFF") and a word
	// ("true"/"false") would each parse as neither a sensible gate nor fail
	// loudly at authoring time — a threshold against either compares as a
	// float64 and fails closed on every node forever, reading as a hardware
	// verdict on healthy hardware.
	"retentionFirstFlipPattern": {
		Name: "retentionFirstFlipPattern", Unit: UnitNone,
		Description:  "the fill pattern (\"0xFF\" or \"0x00\") being verified when the first bit flip was found — omitted when retentionBitFlips is 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"retentionMemoryLocked": {
		Name: "retentionMemoryLocked", Unit: UnitNone,
		Description:  "\"true\" if the tested region was successfully mlocked for the whole hold (pinned in physical RAM, immune to swap and reclaim), \"false\" if the best-effort lock failed — most clusters do not grant CAP_IPC_LOCK to a burn-in pod by default, and a false value does not invalidate the result, it only means the OS was free to swap the region during the hold",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// --- vram-pattern (#649) --------------------------------------------------
	//
	// The runner wrote every word of the working set itself and read it back
	// on the device, so a word reading back wrong IS device memory corruption
	// — Acceptance with no calibration, on the same footing as miscompares
	// and retentionBitFlips. The recommended gates are vramMiscompares Equal
	// 0 and vramCoveragePct GreaterThanOrEqual 80 (runners/vram-pattern/README.md
	// says why 80): the coverage floor is what stops a run that quietly tested
	// a sliver of the part from passing as a full-memory test.
	"vramMiscompares": {
		Name: "vramMiscompares", Unit: UnitNone,
		Description:  "count of 32-bit device-memory words that read back different from what was written, over every pattern, round and device — a word with two wrong bits counts once",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"vramBitFlips": {
		Name: "vramBitFlips", Unit: UnitNone,
		Description:  "count of device-memory BITS that read back wrong — the finer companion to vramMiscompares, as retentionBitFlips is to retentionBytesFlipped",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"vramCoveragePct": {
		Name: "vramCoveragePct", Unit: UnitPercent,
		Description:  "share of the device's TOTAL memory the pattern test wrote and read back, on the least-covered device; the working set is a fraction of what was free at start less a fixed reserve, so a healthy discrete part reads about 85-90% at the default fraction",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The soak's own coverage self-report (#952), the soak-family twin of
	// vramCoveragePct: how much of each device the GEMM load's operand sets
	// occupy. About 1% of a large part with BURNIN_SOAK_MEMORY_FRACTION off;
	// what the fill reached with it on.
	"soakMemoryCoveragePct": {
		Name: "soakMemoryCoveragePct", Unit: UnitPercent,
		Description:  "share of the device's TOTAL memory the soak's GEMM operand sets (and its shared result buffer) occupy, on the least-covered device. About 1% of a large part by default; with BURNIN_SOAK_MEMORY_FRACTION set, the fraction asked for less the fixed 512 MiB reserve and any set the allocator refused. A floor on it is what makes a soak a full-memory soak",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// Last, not a direction: per device it is a capacity, and across devices
	// the runner SUMS it — two dimensions that disagree, the shape eccErrors
	// has (see TestDeviceFoldTablesAgreeWithTheRegistry).
	"vramTestedGB": {
		Name: "vramTestedGB", Unit: UnitGigabytes,
		Description:  "device memory the pattern test covered, summed over devices, in decimal gigabytes",
		Aggregation:  AggLast,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"vramPatternRounds": {
		Name: "vramPatternRounds", Unit: UnitNone,
		Description:  "complete rounds of the pattern set on the device that finished fewest — context for the miscompare count; the first round always completes",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"vramFaultyRanges": {
		Name: "vramFaultyRanges", Unit: UnitNone,
		Description:  "count of 1 GiB working-set ranges, over all devices, holding at least one miscompare — one range is a cell or a row, many is a part; each range is listed on stdout",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// LABELS: a device index, a hex offset, a bit position and a word. A gate
	// on any of them compares a position as a magnitude and fails closed on
	// every node whose fault happened to land elsewhere.
	"vramFirstFaultDevice": {
		Name: "vramFirstFaultDevice", Unit: UnitNone,
		Description:  "index of the lowest-numbered device that read back a wrong word — omitted on a clean run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"vramFirstFaultOffset": {
		Name: "vramFirstFaultOffset", Unit: UnitNone,
		Description:  "byte offset (hex) of the first wrong word within that device's working set — omitted on a clean run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"vramFirstFaultBit": {
		Name: "vramFirstFaultBit", Unit: UnitNone,
		Description:  "lowest bit position (0-31) that was wrong in the first wrong word — omitted on a clean run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"vramFirstFaultPattern": {
		Name: "vramFirstFaultPattern", Unit: UnitNone,
		Description:  "the pattern (walking-ones, walking-zeros, checkerboard, address-in-address, random, retention) being verified when the first wrong word was found — omitted on a clean run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// --- pcie-link-soak (#942) ------------------------------------------------
	//
	// Every reading is taken while a copy is in flight and every count is a
	// delta over the runner's own window, hence Sum for the counters. A link
	// or AER key is OMITTED, never zero, when it could not be read on every
	// device. The recommended gates are pcieLinkDowngrades, pcieAerUncorrectable
	// and pcieCopyMiscompares Equal 0, a pcieAerCorrectablePerHour ceiling, and
	// a pcieBandwidthMinGBs floor calibrated on the platform: what a healthy
	// link carries depends on its generation, width and what shares the root
	// complex, so this project ships no default floor.
	"pcieBandwidthMinGBs": {
		Name: "pcieBandwidthMinGBs", Unit: UnitGigabytesPerSecond,
		Description:  "lowest host-device copy bandwidth over any sample interval, in either direction, on the slowest device — the floor a profile gates; the runner judges none",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieH2dMinGBs": {
		Name: "pcieH2dMinGBs", Unit: UnitGigabytesPerSecond,
		Description:  "lowest host-to-device copy bandwidth over any sample interval, on the slowest device",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieD2hMinGBs": {
		Name: "pcieD2hMinGBs", Unit: UnitGigabytesPerSecond,
		Description:  "lowest device-to-host copy bandwidth over any sample interval, on the slowest device",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieH2dMeanGBs": {
		Name: "pcieH2dMeanGBs", Unit: UnitGigabytesPerSecond,
		Description:  "mean host-to-device copy bandwidth over the window's sample intervals, on the device with the lowest mean — context for the floor",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieD2hMeanGBs": {
		Name: "pcieD2hMeanGBs", Unit: UnitGigabytesPerSecond,
		Description:  "mean device-to-host copy bandwidth over the window's sample intervals, on the device with the lowest mean — context for the floor",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieBandwidthDriftPct": {
		Name: "pcieBandwidthDriftPct", Unit: UnitPercent,
		Description:  "signed split-half drift of total copy bandwidth across the window, 100·(second half − first half)/max, on the device that drifted most negative; negative is a link still slowing when the window ended. The series is the pcie-series.jsonl artifact",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieCopyMiscompares": {
		Name: "pcieCopyMiscompares", Unit: UnitNone,
		Description:  "count of 8-byte words that came back from the device different from what was copied to it, over every checked round trip and device",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieLinkDowngrades": {
		Name: "pcieLinkDowngrades", Unit: UnitNone,
		Description:  "count of confirmed episodes in which a device's link ran below the speed or width both its ends are capable of — a run of at least BURNIN_PCIE_DOWNGRADE_SAMPLES consecutive degraded samples, each read while a copy was in flight; summed over devices",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieLinkDegradedSamples": {
		Name: "pcieLinkDegradedSamples", Unit: UnitNone,
		Description:  "count of samples, confirmed or not, in which a device's link read below the expected speed or width; a non-zero value with no downgrade is a transient the confirmation rule did not count",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieLinkSamples": {
		Name: "pcieLinkSamples", Unit: UnitNone,
		Description:  "samples that read the link state, on the device with fewest — context for the downgrade count. Min across the windows of a segmented soak, as across devices: the thinnest watch any device had in any segment",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieAerCorrectable": {
		Name: "pcieAerCorrectable", Unit: UnitNone,
		Description:  "correctable AER errors that accrued at both ends of each device's link (the device and its upstream port) over the window, summed over devices; a counter reset mid-window adds the new reading",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieAerCorrectablePerHour": {
		Name: "pcieAerCorrectablePerHour", Unit: UnitNone,
		Description:  "correctable AER errors at both ends of the link per hour of the measured window, on the device with the highest rate — the ceiling a profile gates for a correctable-error storm",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieAerUncorrectable": {
		Name: "pcieAerUncorrectable", Unit: UnitNone,
		Description:  "uncorrectable AER errors (non-fatal plus fatal) that accrued at both ends of each device's link over the window, summed over devices; any is a runner Fail",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// LABELS: a link spelled "32.0GT/s-x16" and a PCI address. A gate on one
	// compares a word as a number and fails closed on every node.
	"pcieLinkExpected": {
		Name: "pcieLinkExpected", Unit: UnitNone,
		Description:  "the link device 0 and its upstream port are both capable of, as speed and width (\"32.0GT/s-x16\")",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieLinkWorst": {
		Name: "pcieLinkWorst", Unit: UnitNone,
		Description:  "the lowest speed and the narrowest width device 0's link read in any sample (\"16.0GT/s-x16\"); the per-device record is the per-device.json artifact",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieUpstreamPort": {
		Name: "pcieUpstreamPort", Unit: UnitNone,
		Description:  "PCI address of the root port or switch downstream port at the other end of device 0's link",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- gpudirect-storage (#944) ----------------------------------------------
	//
	// Every figure is over COMPLETE passes only and is folded across devices to
	// the worst. The runner wrote every word of each file itself and verified it
	// twice — on the GPU after the cuFile read, and on the host with an
	// independent O_DIRECT read — so a wrong word is corruption on the direct
	// path, Acceptance with no calibration. There is no bandwidth floor to
	// recommend: like disk-io, it depends on the drive, filesystem and topology,
	// and is pinned from a measured fleet baseline, never a datasheet.
	"gdsWriteBandwidthGBs": {
		Name: "gdsWriteBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:  "slowest complete pass's GPU-memory-to-NVMe write bandwidth through GPUDirect Storage, including the fdatasync that makes it durable, on the slowest device",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsReadBandwidthGBs": {
		Name: "gdsReadBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:  "slowest complete pass's NVMe-to-GPU-memory read bandwidth through GPUDirect Storage, on the slowest device; the verify time is excluded",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsWriteLatencyUs": {
		Name: "gdsWriteLatencyUs", Unit: UnitMicroseconds,
		Description:  "mean latency of one cuFileWrite of GDS_IO_KB, on the device with the worst mean",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsWriteP99LatencyUs": {
		Name: "gdsWriteP99LatencyUs", Unit: UnitMicroseconds,
		Description:  "99th-percentile latency of one cuFileWrite of GDS_IO_KB, on the device with the worst tail",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsReadLatencyUs": {
		Name: "gdsReadLatencyUs", Unit: UnitMicroseconds,
		Description:  "mean latency of one cuFileRead of GDS_IO_KB, on the device with the worst mean",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsReadP99LatencyUs": {
		Name: "gdsReadP99LatencyUs", Unit: UnitMicroseconds,
		Description:  "99th-percentile latency of one cuFileRead of GDS_IO_KB, on the device with the worst tail",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsMiscompares": {
		Name: "gdsMiscompares", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of 32-bit words that read back wrong into GPU memory through cuFile, over every pass and device",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsHostMiscompares": {
		Name: "gdsHostMiscompares", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of 32-bit words wrong in the file as read back by the HOST with O_DIRECT, bypassing cuFile — the end-to-end check that the bytes reached storage in the right place; wrong here and clean in gdsMiscompares means storage or the write path, the reverse means the read DMA",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsIoErrors": {
		Name: "gdsIoErrors", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of EIO results from cuFile transfers and fdatasync, totalled over every device including one whose pass the error ended; a zero is a measurement",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gdsVerifiedGB": {
		Name: "gdsVerifiedGB", Unit: UnitGigabytes,
		Description:  "data written, read back and verified through GPUDirect Storage, summed over passes and devices, in decimal gigabytes",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gdsPasses": {
		Name: "gdsPasses", Unit: UnitNone,
		Description:  "complete write-read-verify passes on the device that finished fewest — context for the counts; the first pass always completes",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// LABELS: a backend list, versions, a device index, a hex offset and a
	// side. A gate on any of them compares a word or a position as a magnitude.
	"gdsBackends": {
		Name: "gdsBackends", Unit: UnitNone,
		Description:  "the direct-path backends the host's cuFile driver reports (nvme, nvmeof, nvme-p2pdma)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gdsNvfsVersion": {
		Name: "gdsNvfsVersion", Unit: UnitNone,
		Description:  "major.minor of the GPUDirect Storage kernel driver as the host's cuFile reports it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cufileVersion": {
		Name: "cufileVersion", Unit: UnitNone,
		Description:  "the host libcufile's version number (cuFileGetVersion) — omitted where the library is too old to report it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gdsFirstFaultDevice": {
		Name: "gdsFirstFaultDevice", Unit: UnitNone,
		Description:  "index of the lowest-numbered device whose file read back a wrong word — omitted on a clean run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gdsFirstFaultOffset": {
		Name: "gdsFirstFaultOffset", Unit: UnitNone,
		Description:  "byte offset (hex) of the first wrong word in that device's file — omitted on a clean run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gdsFirstFaultSide": {
		Name: "gdsFirstFaultSide", Unit: UnitNone,
		Description:  "which check found the first wrong word: gpu (the cuFile read back into GPU memory) or host (the independent O_DIRECT read) — omitted on a clean run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- p2p-link-soak (#941) ------------------------------------------------
	//
	// Peer copies round-robin over every DIRECTED link between the node's
	// accelerators for the whole window (runners/common/p2p_soak.h).
	// A link's bandwidth floor is its worst window; the gated figure is the
	// worst link's floor. A floor depends on the part and the link generation,
	// so it is a profile threshold, never an internal Fail. Every word that
	// crosses is verified on the receiver, so p2pMiscompares is Acceptance
	// with no calibration, like miscompares.
	"p2pLinkMinBandwidthGBs": {
		Name: "p2pLinkMinBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:  "peer-copy bandwidth of the slowest directed GPU-to-GPU link in its worst window, in GB/s — the floor a degraded NVLink/XGMI lane or a narrow-trained PCIe path shows up in",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"p2pLinkBandwidthSpreadPct": {
		Name: "p2pLinkBandwidthSpreadPct", Unit: UnitPercent,
		Description:       "(fastest - slowest) / fastest of the directed links' bandwidth floors, in percent; a healthy mesh of like links is flat, so one slow link reads high however fast the others are. The runner skips a single-device node rather than print n/a, but gate it RequiredIfMeasurable like every spread",
		Aggregation:       AggMax,
		Combination:       CombineMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"p2pLinkWindowSpreadPct": {
		Name: "p2pLinkWindowSpreadPct", Unit: UnitPercent,
		Description:       "the largest (best window - worst window) / best window of any one link over the soak, in percent — a link that degraded or flapped while warm. n/a when the budget was one window (under ten seconds), so gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		Combination:       CombineMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"p2pMiscompares": {
		Name: "p2pMiscompares", Unit: UnitNone,
		Description:  "count of 32-bit words that arrived over a peer link different from what the source wrote, over every link and batch; any nonzero is a Fail",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"p2pLinkErrors": {
		Name: "p2pLinkErrors", Unit: UnitNone,
		Description:  "link-level error events counted over the soak window, each link differenced on its own and summed over devices: on NVLink 4 and earlier the replay, recovery, CRC and ECC counters through NVML, on NVLink 5 the NVML_FI_DEV_NVLINK_COUNT_* packet-error, integrity, discard and link-recovery fields, or XGMI correctable plus uncorrectable through the amdgpu RAS sysfs. n/a where the hardware has no such counter (no NVLink, no XGMI); omitted when a link went down and its counts could not be differenced",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"p2pLinkUncorrectedErrors": {
		Name: "p2pLinkUncorrectedErrors", Unit: UnitNone,
		Description:  "uncorrectable link error events over the soak window, summed over devices: XGMI ue + de through the amdgpu RAS sysfs, or on NVLink 5 the link recoveries that failed and took the link down (NVML_FI_DEV_NVLINK_COUNT_LINK_RECOVERY_FAILED_EVENTS). n/a on NVLink 4 and earlier, where NVML exposes no such counter and an uncorrectable NVLink fault surfaces as Xid 74 in xidFatalEvents",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// NVLink per-link health (#679), read through NVML at both ends of the
	// p2p-link-soak window and of the CUDA soak family's load
	// (runners/common/nvlink_health.h). Every one is n/a on
	// a node with no NVLink and omitted when a device's links could not be read.
	"nvlinkLinksDown": {
		Name: "nvlinkLinksDown", Unit: UnitNone,
		Description:       "NVLinks that were active at the start of the soak window and are not at the end, summed over devices. A link NVML reports asleep (a power state) is not down; one reported active with traffic disabled is. Any nonzero is a link lost under load",
		Aggregation:       AggSum,
		Combination:       CombineSum,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"nvlinkLinksSlowed": {
		Name: "nvlinkLinksSlowed", Unit: UnitNone,
		Description:       "active NVLinks whose NVML-reported speed (NVML_FI_DEV_NVLINK_GET_SPEED) is lower at the end of the soak window than at the start — retrained to a slower rate under load — summed over devices",
		Aggregation:       AggSum,
		Combination:       CombineSum,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"nvlinkLinkSpeedMinMBs": {
		Name: "nvlinkLinkSpeedMinMBs", Unit: UnitMegabytesPerSecond,
		Description:       "the lowest per-link NVLink speed NVML reports over every active link of every device, at either end of the soak window, in MB/s (NVML_FI_DEV_NVLINK_GET_SPEED, \"NVLink Speed in MBps\"). What NVML reports for a healthy link of each generation is not published, so calibrate it before gating; n/a where the driver has no speed field",
		Aggregation:       AggMin,
		Combination:       CombineMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"nvlinkSymbolErrors": {
		Name: "nvlinkSymbolErrors", Unit: UnitNone,
		Description:       "NVLink 5 receive symbol errors over the soak window, summed over links and devices (NVML_FI_DEV_NVLINK_COUNT_SYMBOL_ERRORS). These are corrected by FEC and a healthy link raises them at its raw error rate, so they are NOT in p2pLinkErrors; gate a calibrated ceiling, never Equal 0. n/a before NVLink 5",
		Aggregation:       AggSum,
		Combination:       CombineSum,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"nvlinkEffectiveErrors": {
		Name: "nvlinkEffectiveErrors", Unit: UnitNone,
		Description:       "NVLink 5 effective errors over the soak window, summed over links and devices (NVML_FI_DEV_NVLINK_COUNT_EFFECTIVE_ERRORS, \"Sum of the number of errors in each Nvlink packet\"). Kept apart from p2pLinkErrors until a fleet has measured its healthy rate; n/a before NVLink 5",
		Aggregation:       AggSum,
		Combination:       CombineSum,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"p2pActiveLinksMin": {
		Name: "p2pActiveLinksMin", Unit: UnitNone,
		Description:  "the fewest scale-up links any one device had up at the end of the soak: active NVLinks through nvmlDeviceGetNvLinkState. A GPU that lost a link still reaches its peers, so this count, not bandwidth, is what shows it. n/a with no NVLink, and on the ROCm runner, which does not read an XGMI link count",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"p2pLinkCount": {
		Name: "p2pLinkCount", Unit: UnitNone,
		Description:  "directed GPU-to-GPU links the soak measured: n x (n - 1) for n devices",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"p2pBufferBytes": {
		Name: "p2pBufferBytes", Unit: UnitNone,
		Description:  "bytes in one peer copy (BURNIN_P2P_BUFFER_MB); the configuration the bandwidth was measured at",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"p2pWindows": {
		Name: "p2pWindows", Unit: UnitNone,
		Description:  "windows the soak was cut into; each link's floor is its worst window",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"p2pWindowS": {
		Name: "p2pWindowS", Unit: UnitSeconds,
		Description:  "length of one window, in seconds",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"p2pCycles": {
		Name: "p2pCycles", Unit: UnitNone,
		Description:  "complete round-robin passes over every link; at least one however short the budget",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	// A LABEL: "src->dst" runtime device ordinals.
	"p2pWorstLink": {
		Name: "p2pWorstLink", Unit: UnitNone,
		Description:  "the directed link (src->dst, runtime device ordinals) whose floor is p2pLinkMinBandwidthGBs",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// TWO SOURCES, BOTH READING /dev/kmsg, DIFFERENT WINDOWS — a deliberate
	// decision, not the drift #311 fixed. runners/host-health counts Xid lines
	// (and, on any vendor, the amdgpu reset/RAS lines its own broader
	// kernelHwErrors heuristic matches) over ITS OWN, usually short, Node-scope
	// window. runners/thermal-soak and runners/gpu-burn (and their -rocm
	// counterparts) additionally count them over THEIR OWN load window — the
	// specific interval this test held the part under stress — using a
	// deliberately NARROWER amdgpu pattern than host-health's (see
	// runners/common/kmsg/kmsg_watch.h), because this reaches an
	// Acceptance gate rather than host-health's Evidence-only kernelHwErrors,
	// and a false positive here is a fabricated hardware verdict rather than a
	// merely-noisy diagnostic.
	//
	// This is safe for the SAME reason foldMetrics' Sum aggregation is safe
	// across a segmented soak's windows: each source counts only what it
	// itself observed, in its own scope, and Combination:CombineSum is what a
	// Group-scope collective's multiple ranks already rely on to mean "the
	// total across every reporter", not "one reporter's exclusive domain". A
	// profile running BOTH host-health and a soak test gets two independent
	// TestResults, each honestly scoped to what THAT test's own window covered
	// — not one shared counter two runners race to write.
	//
	// On AMD, the value counts amdgpu reset/uncorrectable-RAS log lines rather
	// than an NVIDIA Xid; the name is kept rather than split, matching the
	// busBandwidthGBs precedent in runners/nccl: the SEVERITY CLASS this name
	// means — a driver-logged, catastrophic, kernel-log-visible GPU fault — is
	// vendor-independent even though the literal word "Xid" is NVIDIA's own.
	"xidEvents": {
		Name: "xidEvents", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of driver-logged catastrophic GPU faults during the test window — NVIDIA Xid errors, or on AMD hardware the soak family's own amdgpu reset/uncorrectable-RAS pattern. host-health declares it n/a on a node it positively established has no NVIDIA GPU and no NVIDIA driver, where an Xid cannot occur; amdgpu faults are amdgpuFatalEvents there",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// deviceLost counts accelerators that stopped responding AFTER completing
	// an iteration: a kernel, launch or counter read that failed on a device
	// the same work had already succeeded on. The soak engines exit 1 when it
	// is non-zero and print it the moment it happens, so a gate on it holds
	// even when the pod is ended before its final report. A failure before
	// the first iteration is not counted; that is an Error (exit 3).
	// Windowed, hence Sum; across ranks the worst rank describes the group.
	"deviceLost": {
		Name: "deviceLost", Unit: UnitNone,
		Description:  "count of accelerators that stopped responding during the test window after completing at least one iteration — off the bus, an uncorrectable ECC error, a kernel that died mid-soak",
		Aggregation:  AggSum,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The CODE, which is a different quantity from the COUNT above and must not
	// be confused with it. DCGM's DCGM_FI_DEV_XID_ERRORS holds "the specific
	// XID error" rather than a running total, so it answers "which" and never
	// "how many" — dcgm-diag reported a subtraction of two such codes as
	// xidEvents until #311, and read 0 for a GPU sitting at one code all window.
	//
	// Evidence rather than Acceptance, for a reason that outlives the naming
	// fix: dcgm-diag's OWN reading is LIFETIME-scoped, so a non-zero code may
	// name an Xid from weeks before this run — gating on it would condemn a
	// node for history the test never observed. The window-scoped COUNT is
	// xidEvents, above.
	//
	// runners/thermal-soak and runners/gpu-burn (NVIDIA only — there is no AMD
	// equivalent numeric code, see kmsg/kmsg_watch.h) ALSO emit this name, and
	// their reading is WINDOW-scoped — the specific Xid, if any, seen during
	// THAT TEST'S OWN load window — which is why it stays Evidence rather than
	// gaining Acceptance now that a second, safer-scoped source exists: under a
	// SEGMENTED soak, AggLast keeps only the final segment's window-scoped
	// code, so an earlier segment's Xid can vanish from the aggregate even
	// though xidEvents (Sum) still correctly counts it. That loss is
	// acceptable for a field nothing may gate on and unacceptable for one that
	// could, which is exactly why this field stays Evidence-only.
	"lastXidCode": {
		Name: "lastXidCode", Unit: UnitNone,
		Description:  "code of the most recent NVIDIA Xid error. dcgm-diag reads a lifetime-scoped device field and prints 0 when it reads 0; the soak family extracts the code from the kmsg line within that test's own load window and OMITS the key when no code was extracted — its 0 would be a value nobody measured. Which Xid, never how many — the count is xidEvents",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"remappedRows": {
		Name: "remappedRows", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of device memory rows the driver has remapped; a rising count is a degrading part even while every test still passes",
		Aggregation:  AggLast,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
		// NOT MayBeUnmeasurable — same reasoning as eccErrors just above: n/a
		// only on the specific SKUs that have no ECC subsystem, not on every
		// single-device node. See that comment.
	},
	// The row remapper's two ACTIONABLE states, as opposed to remappedRows'
	// lifetime history. Both are CURRENT state read from the driver, so AggLast:
	// summing them across the windows of a soak would count one outstanding
	// remap once per window. A part with no ECC subsystem, or AMD (no remapper),
	// declares them n/a; that is why a gate on them is normally written
	// RequiredIfMeasurable, but not MayBeUnmeasurable (see remappedRows).
	"remappedRowsFailure": {
		Name: "remappedRowsFailure", Unit: UnitNone,
		Description:  "count of GPUs reporting a row remap that FAILED, meaning the part has no spare rows left to repair itself; non-zero is a part to replace, not a historical count",
		Aggregation:  AggLast,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"remappedRowsPending": {
		Name: "remappedRowsPending", Unit: UnitNone,
		Description:  "count of GPUs with a row remap recorded but not yet applied; a reset is needed to complete it, so a node reporting one is not yet in its repaired state",
		Aggregation:  AggLast,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// --- Extended NVML telemetry the soak kinds read (thermal-soak, gpu-burn, power-swing).
	// Each is n/a when every device's driver has nothing to report, and omitted when a read failed.
	"peakMemTempC": {
		Name: "peakMemTempC", Unit: UnitCelsius,
		Description:  "peak memory (HBM or GDDR) temperature observed during the test, from NVML's memory-temperature field. n/a on parts and drivers that do not expose it",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"minThermalMarginC": {
		Name: "minThermalMarginC", Unit: UnitCelsius,
		Description:  "the smallest distance, in degrees, between the GPU and its nearest slowdown threshold seen during the test (negative once past it). A part that spends the soak a few degrees from slowdown is one hot day from throttling even if it never throttled here. n/a on drivers before the margin query",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"peakFanSpeedPct": {
		Name: "peakFanSpeedPct", Unit: UnitPercent,
		Description:  "highest commanded fan speed, as a percentage of the product's maximum, across the part's fans during the test (can exceed 100); per-fan peaks are in per-device.json. A cooling-policy reading rather than a health one, so it explains a thermal verdict and does not decide one. n/a on a part with no fans",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"powerViolationS": {
		Name: "powerViolationS", Unit: UnitSeconds,
		Description:  "seconds the driver held the clock below its request because of the power limit during this test, from NVML's cumulative violation counter differenced over the window; it catches events shorter than a sample interval. Evidence: a full-load soak is expected to sit at its power cap, so the figure depends on the configured limit",
		Aggregation:  AggSum,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"thermalViolationS": {
		Name: "thermalViolationS", Unit: UnitSeconds,
		Description:  "seconds the driver held the clock below its request because of software thermal slowdown during this test, from NVML's cumulative counter differenced over the window; it catches events shorter than a sample interval. n/a on drivers without the counter",
		Aggregation:  AggSum,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"boardLimitViolationS": {
		Name: "boardLimitViolationS", Unit: UnitSeconds,
		Description:  "seconds the clock was held down by a board-level limit during this test, from NVML's cumulative counter differenced over the window. n/a on drivers without the counter",
		Aggregation:  AggSum,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"reliabilityViolationS": {
		Name: "reliabilityViolationS", Unit: UnitSeconds,
		Description:  "seconds the clock was held down for reliability (voltage and frequency limits) during this test, from NVML's cumulative counter differenced over the window. n/a on drivers without the counter",
		Aggregation:  AggSum,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"minPcieLinkGen": {
		Name: "minPcieLinkGen", Unit: UnitNone,
		Description:  "lowest PCIe link generation the device trained to while under load. Absolute and SKU-specific: compare it with maxPcieLinkGen, not with a fleet constant. n/a where the link is not PCIe",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"minPcieLinkWidth": {
		Name: "minPcieLinkWidth", Unit: UnitNone,
		Description:  "lowest PCIe link width (lanes) the device trained to while under load; a link that trained narrow reads low here. n/a where the link is not PCIe",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"maxPcieLinkGen": {
		Name: "maxPcieLinkGen", Unit: UnitNone,
		Description:  "highest PCIe link generation the device and its slot can train to, read back so minPcieLinkGen can be audited against it; a capability, not a health reading",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"maxPcieLinkWidth": {
		Name: "maxPcieLinkWidth", Unit: UnitNone,
		Description:  "widest PCIe link the device and its slot can train to, read back so minPcieLinkWidth can be audited against it; a capability, not a health reading",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// dcgm-diag's uncorrectable (DBE) ECC count, differenced across the diag's
	// own sampling window. Registered so a profile can gate it (#950): dcgm-diag
	// measured it from the start and nothing failed a node on it. Its own name,
	// not eccUncorrected: DCGM's aggregate DBE field is a different counter from
	// NVML's volatile one the soaks difference. DCGM's correctable twin,
	// eccSbeTotal, stays unregistered evidence: a few SBEs is a working part.
	"eccDbeTotal": {
		Name: "eccDbeTotal", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of uncorrectable (double-bit) ECC errors DCGM recorded DURING the dcgm-diag run: DCGM_FI_DEV_ECC_DBE_AGG_TOTAL differenced across the sampling window, summed over GPUs. Omitted when the field read N/A or fewer than two samples arrived; n/a when a counter went backwards (a reset destroyed the window's evidence). Gate Equal 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// host-health's window delta of the fatal AER counters (aer_dev_fatal),
	// summed over every PCIe device that exposes them. The lifetime form
	// (pcieAerFatalTotal) is history and stays evidence; the delta is a fatal
	// link error during this test, which is what a gate belongs on (#950).
	"pcieAerFatal": {
		Name: "pcieAerFatal", Unit: UnitNone,
		FaultCounter: true,
		Description:  "fatal PCIe AER errors recorded DURING the host-health window: the sysfs aer_dev_fatal totals differenced across the window, summed over every device that exposes them. n/a when the runner established the host reports no fatal AER (pci=noaer, or a readable PCI tree with no aer_dev_fatal anywhere); omitted when the tree or a reading was unavailable, so a gate fails closed. Gate Equal 0, RequiredIfMeasurable",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieReplayErrors": {
		Name: "pcieReplayErrors", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of PCIe replay events on the device's link — a link-integrity signal that usually precedes a bandwidth shortfall",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"tcpRetransmits": {
		Name: "tcpRetransmits", Unit: UnitNone,
		Description:  "count of TCP segment retransmissions during the test, summed over all parallel streams. Gate it Equal 0 only on slow links; at 100G and above gate tcpRetransmitRate instead. The signal worth gating on: a link that reaches line rate while retransmitting heavily has a problem that throughput alone will not show, and it will surface later as tail latency in a collective",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// fabric-bw (#685): libfabric's fabtests over whichever provider the node
	// lands on. Deliberately NOT bandwidthGbps/latencyUs: those are perftest's
	// RDMA-write figures over verbs, and this is RDM send/receive through
	// libfabric over verbs, efa, cxi or tcp — a different measurand, which a
	// profile running both kinds must be able to compare rather than overwrite.
	// No baseline exists yet; the sample carries no thresholds.
	"fabricBandwidthGbps": {
		Name: "fabricBandwidthGbps", Unit: UnitGigabitsPerSecond,
		Description:  "unidirectional RDM send bandwidth between two nodes through libfabric (fabtests fi_rdm_bw, the -m row's MB/sec x 8/1000), over the provider named in fabricProvider",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLatencyUs": {
		Name: "fabricLatencyUs", Unit: UnitMicroseconds,
		Description:  "one-way latency through libfabric: fabtests fi_rdm_pingpong usec/xfer, which is half the measured round trip, over the provider named in fabricProvider",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"tcpRetransmitRate": {
		Name: "tcpRetransmitRate", Unit: UnitNone,
		Description:  "TCP segments retransmitted per gigabyte the sender transmitted, summed over every parallel stream. The gate to write at 100G and above, where tcpRetransmits Equal 0 false-fails a healthy path: a count grows with link speed and test length, a rate does not. Pin the ceiling from a measured baseline, never from a spec. Omitted when iperf3 reported no byte count",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricProvider": {
		Name: "fabricProvider", Unit: UnitNone,
		Description:  "the libfabric provider the measurement ran over, as fi_info names it (verbs;ofi_rxm, efa, cxi, tcp, ...). A label: gate on the provider with BURNIN_FABRIC_EXPECT_PROVIDER, which fails the link when it differs, not with a threshold",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"linkRateGbps": {
		Name: "linkRateGbps", Unit: UnitGigabitsPerSecond,
		Description:  "the rate the port under the measured libfabric domain NEGOTIATED, from sysfs: an RDMA port's rate line, or a netdev's speed. Not a measurement of traffic — a port that trained below its class carries less and still passes a link test, which is what this catches",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkWidth": {
		Name: "linkWidth", Unit: UnitNone,
		Description:  "lanes the RDMA port under the measured libfabric domain is running, from the NX in its sysfs rate line. n/a on a plain netdev (tcp, cxi), whose sysfs carries no lane count — so gate it RequiredIfMeasurable on a mixed fleet",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkState": {
		Name: "linkState", Unit: UnitNone,
		Description:  "state of the port under the measured libfabric domain, from sysfs: ACTIVE/DOWN/... for an RDMA port, up/down/... for a netdev. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tcpStreams": {
		Name: "tcpStreams", Unit: UnitNone,
		Description:  "parallel TCP streams the test ran, sized to the link (one per 25 Gb/s, 4 when the speed is unreadable) or set by TCP_BASELINE_STREAMS. Context for tcpThroughputGbps: a floor measured at 8 streams is not comparable with one measured at 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tcpStreamImbalancePct": {
		Name: "tcpStreamImbalancePct", Unit: UnitPercent,
		Description:  "(fastest - slowest) / fastest x 100 across the parallel streams' own sender rates. Evidence: a path that steers flows unevenly can keep a healthy sum. n/a with a single stream, where there is nothing to compare",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorCount": {
		Name: "acceleratorCount", Unit: UnitNone,
		Description:  "how many accelerators the node's PCI bus reports. A legitimate acceptance gate, unlike the identity strings beside it: a node that should hold eight cards and reports seven has lost one, and that is a hardware fault rather than a fact about which vendor made it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ioErrors": {
		Name: "ioErrors", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of I/O errors observed during a storage test. A zero here IS a measurement — the run reached the device and counted none — unlike a bandwidth figure, which is omitted when nothing moved rather than reported as zero",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicLinkDownEvents": {
		Name: "nicLinkDownEvents", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of link-down transitions on the node's fabric NICs during the test window",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicRxErrors": {
		Name: "nicRxErrors", Unit: UnitNone,
		Description:  "receive errors the kernel counted on the node's physical network interfaces during the window (sysfs statistics/rx_errors, summed). Driver-independent: every driver fills the generic netdev counters it can",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicTxErrors": {
		Name: "nicTxErrors", Unit: UnitNone,
		Description:  "transmit errors counted on the node's physical network interfaces during the window (sysfs statistics/tx_errors, summed)",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicRxCrcErrors": {
		Name: "nicRxCrcErrors", Unit: UnitNone,
		Description:  "frames received with a bad CRC during the window (sysfs statistics/rx_crc_errors, summed): corruption on the wire, a cable or a transceiver",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicRxMissedErrors": {
		Name: "nicRxMissedErrors", Unit: UnitNone,
		Description:  "frames the NIC dropped for lack of receive buffer during the window (sysfs statistics/rx_missed_errors, summed)",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicTempC": {
		Name: "nicTempC", Unit: UnitCelsius,
		Description:  "hottest NIC temperature the kernel's hwmon interface reported (temp*_input under the interface's device). Omitted, not zeroed, when the driver or firmware registers no hwmon device, which depends on the kernel version and the card",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicDrivers": {
		Name: "nicDrivers", Unit: UnitNone,
		Description:  "comma-separated kernel driver names bound to the node's physical network interfaces (mlx5_core, ionic). A list of labels, not a number",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"rdmaHwCounters": {
		Name: "rdmaHwCounters", Unit: UnitNone,
		Description:  "every RDMA hw_counters file NOT in the gated allow-list that moved during the window, as name=delta pairs (\"none\" when nothing moved). A LABEL: names are whatever the driver or, for ionic, the device firmware publishes, so none is safe to gate. Promote one to its own metric once it is confirmed in upstream driver source",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"devlinkStatus": {
		Name: "devlinkStatus", Unit: UnitNone,
		Description:  "whether the node's devlink health reporters could be read: ok|unsupported|error. unsupported is a kernel, namespace or permission refusal and is why every devlink metric is OMITTED there, so a gate on one fails closed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"devlinkReporters": {
		Name: "devlinkReporters", Unit: UnitNone,
		Description:  "how many devlink health reporters the kernel listed (a count, not a verdict)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"devlinkReportersUnhealthy": {
		Name: "devlinkReportersUnhealthy", Unit: UnitNone,
		Description:  "how many devlink health reporters were in the ERROR state when the window ended. Omitted when no reporter was listed, so a node with nothing to read does not certify itself with a zero",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"devlinkUnhealthyReporters": {
		Name: "devlinkUnhealthyReporters", Unit: UnitNone,
		Description:  "comma-separated bus/device/reporter names in the ERROR state. A list of labels; gate on devlinkReportersUnhealthy",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"devlinkHealthErrors": {
		Name: "devlinkHealthErrors", Unit: UnitNone,
		Description:  "errors recorded by devlink health reporters during the window (summed error-count deltas). Omitted when the set of reporters changed mid-window, since the two sums would not be comparable",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"devlinkHealthRecoveries": {
		Name: "devlinkHealthRecoveries", Unit: UnitNone,
		Description:  "recoveries devlink health reporters performed during the window. Evidence: a recovery follows an error already counted by devlinkHealthErrors",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"soakIterations": {
		Name: "soakIterations", Unit: UnitNone,
		Description:  "windows a fabric soak attempted. Context for soakFailedIterations: two failures in ten is a different link from two in a thousand",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"soakFailedIterations": {
		Name: "soakFailedIterations", Unit: UnitNone,
		FaultCounter: true,
		Description:  "windows that failed or timed out during a fabric soak. A counter, so a healthy soak reports exactly zero and Equal 0 is safe from day one — unlike the bandwidth figures, which need a measured baseline first",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"soakConnectFailures": {
		Name: "soakConnectFailures", Unit: UnitNone,
		FaultCounter: true,
		Description:  "windows refused at the server's control port, before any traffic was attempted. Deliberately NOT part of soakFailedIterations: a refusal happens before the fabric is touched, so it is evidence about the runner's own restart timing and never about the link (#496). A counter, so Equal 0 is safe from day one",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"soakConnectRetries": {
		Name: "soakConnectRetries", Unit: UnitNone,
		Description:  "control-connection attempts that were refused and succeeded on a later try within the same window. Evidence, not acceptance: a retried window measured the link and passed honestly, but a soak retrying most of its windows is describing a restart race worth knowing about rather than a healthy fabric",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"serverLinkErrorEvents": {
		Name: "serverLinkErrorEvents", Unit: UnitNone,
		Description:  "linkErrorEvents as read at the fabric soak's SERVER end, over every ACTIVE rail on that node: the far end of every window. The server sends its counter snapshots to the client over the control channel after the client's last window, and the client, which decides the pair, reports the delta. n/a when the server could not be asked, no counter could be read, any counter of interest was missing or pegged on any of its rails at either end, or one went backwards",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"serverFabricRailsRead": {
		Name: "serverFabricRailsRead", Unit: UnitNone,
		Description:  "how many ACTIVE RDMA ports on the server node had their error counters read for serverLinkErrorEvents. Context for a zero, as fabricRailsRead is for the client. Omitted when serverLinkErrorEvents is n/a",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricRailsRead": {
		Name: "fabricRailsRead", Unit: UnitNone,
		Description:  "how many ACTIVE RDMA ports on the client node had their error counters read for linkErrorEvents. Context for a zero: one rail read on a node with eight is a different claim from eight of eight. Omitted when no counter was read",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"soakServerRestarts": {
		Name: "soakServerRestarts", Unit: UnitNone,
		Description:  "how many times the server end started perftest for a window during a soak: a listener for a forward window, the sender for a reverse one. Evidence from the non-deciding end: it should track the client's iteration count, and a large gap means windows never reached it",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"linkErrorEvents": {
		Name: "linkErrorEvents", Unit: UnitNone,
		FaultCounter: true,
		Description:  "sum of the port error counters that MOVED during the soak, over every ACTIVE rail on the client node and not only the one carrying the traffic — symbol errors, link recoveries, link-downs, receive errors. A DELTA, never a lifetime total: a NIC up for two hundred days carries a large count that says nothing about the last four hours. Unmeasurable (n/a) when no sysfs counter could be read, when ANY counter of interest could not be read on any active rail at either end (missing file, or pegged at its width's ceiling, where a zero delta would mean \"saturated\" rather than \"clean\"), or when a counter went backwards because the port was reset mid-soak. See linkErrorCountersRead",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},

	// The shared fabric counter reader (#948, internal/fabriccounters, stamped
	// into every Go fabric runner; runners/nccl-rocm/fabric_counters.h for the
	// C++ one). Every figure is a delta over the measurement, read on the
	// ports the runner exercised. An unread figure is OMITTED, never 0; a
	// counter that went backwards or vanished makes the run Error.
	"fabricErrorDelta": {
		Name: "fabricErrorDelta", Unit: UnitNone,
		FaultCounter: true,
		Description:  "sum of the error-class fabric counters that moved during the measurement, over the ports this end exercised: the RDMA port counters that move only on a marginal link (symbol_error, link_error_recovery, link_downed, port_rcv_errors, port_rcv_remote_physical_errors, local_link_integrity_errors, excessive_buffer_overrun_errors) plus the driver's post-FEC frame errors and uncorrectable FEC blocks read through ethtool (mlx5_core, bnxt_en). Congestion counters are NOT included. A delta, never a lifetime total. Omitted when no error counter could be read; the run is Error when one went backwards or disappeared. On a Pair this is the client end; the server reports serverFabricErrorDelta. Gate Equal 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"serverFabricErrorDelta": {
		Name: "serverFabricErrorDelta", Unit: UnitNone,
		FaultCounter: true,
		Description:  "fabricErrorDelta as read by a Pair's SERVER end on its own ports. A separate name because a Pair's metrics merge with the client winning a shared key, and the far end of a link is half of the evidence about it. Gate Equal 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricErrorDetail": {
		Name: "fabricErrorDetail", Unit: UnitNone,
		Description:  "the fabric error counters that moved, worst first, as '<port> <source>/<counter> +<n>'. A label, so a repair can be sent to the right port; omitted when nothing moved",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricPortsRead": {
		Name: "fabricPortsRead", Unit: UnitNone,
		Description:  "how many exercised fabric ports were read at both ends of the measurement. Context for a zero fabricErrorDelta: one port of eight is a different claim from eight of eight",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricPauseFramesDelta": {
		Name: "fabricPauseFramesDelta", Unit: UnitNone,
		Description:  "pause frames sent and received during the measurement, link-level and every PFC priority (mlx5_core rx/tx_prio<N>_pause and *_pause_ctrl_phy, bnxt_en rx/tx_pause_frames and *_pfc_ena_frames_pri<N>). Congestion, which a healthy lossless fabric shows under load: evidence, compared across nodes rather than gated Equal 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricEcnMarkedDelta": {
		Name: "fabricEcnMarkedDelta", Unit: UnitNone,
		Description:  "RoCE packets that arrived ECN-marked during the measurement (hw_counters np_ecn_marked_roce_packets). Congestion evidence",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricCnpSentDelta": {
		Name: "fabricCnpSentDelta", Unit: UnitNone,
		Description:  "RoCE congestion notification packets this end sent during the measurement (hw_counters np_cnp_sent). Congestion evidence",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricCnpHandledDelta": {
		Name: "fabricCnpHandledDelta", Unit: UnitNone,
		Description:  "RoCE congestion notification packets this end received and acted on during the measurement (hw_counters rp_cnp_handled). Congestion evidence",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricOutOfSequenceDelta": {
		Name: "fabricOutOfSequenceDelta", Unit: UnitNone,
		Description:  "RoCE packets received out of sequence during the measurement (hw_counters out_of_sequence and packet_seq_err): drops recovered by retransmission. Evidence; a lossless fabric shows few",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricFecCorrectedBitsDelta": {
		Name: "fabricFecCorrectedBitsDelta", Unit: UnitNone,
		Description:  "bits the FEC corrected on received traffic during the measurement (ethtool rx_corrected_bits_phy on mlx5_core, rx_corrected_bits on bnxt_en). The FEC doing its job: gate fabricPreFecBer, never this Equal 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricFecUncorrectableBlocksDelta": {
		Name: "fabricFecUncorrectableBlocksDelta", Unit: UnitNone,
		FaultCounter: true,
		Description:  "FEC blocks the code could not correct during the measurement: frames lost on the wire (bnxt_en rx_fec_uncorrectable_blocks; mlx5 exposes it only over ethtool netlink, so it is omitted there). Also counted in fabricErrorDelta. Gate Equal 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricPreFecBer": {
		Name: "fabricPreFecBer", Unit: UnitNone,
		Description:  "pre-FEC bit error rate over the measurement on the WORST exercised port: corrected bits per bit received, a plain decimal fraction. Received bits are the driver's own counter (8 x rx_bytes_phy on mlx5_core, rx_bits on bnxt_en) or, where the driver has none, line rate times the window. Gate LessThanOrEqual a profile-chosen rate",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricSymbolErrorRate": {
		Name: "fabricSymbolErrorRate", Unit: UnitNone,
		Description:  "symbol errors per bit received over the measurement on the WORST exercised port: PCS symbol errors per received bit where the driver counts them (mlx5_core, bnxt_en), otherwise the RDMA port's symbol_error per bit of port_rcv_data. A rate, so a gate can tolerate a long soak's handful where Equal 0 on the count cannot. Gate LessThanOrEqual",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricOpticModulesRead": {
		Name: "fabricOpticModulesRead", Unit: UnitNone,
		Description:  "pluggable modules on the exercised ports whose EEPROM was read and decoded (SFF-8636 or CMIS). The read needs CAP_NET_ADMIN; without it every fabricOptic* figure is omitted",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricOpticTempMaxC": {
		Name: "fabricOpticTempMaxC", Unit: UnitCelsius,
		Description:  "hottest module temperature in degrees Celsius on the exercised ports at the end of the measurement, read from module EEPROM",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricOpticTempRiseC": {
		Name: "fabricOpticTempRiseC", Unit: UnitCelsius,
		Description:  "the largest rise in module temperature, in degrees Celsius, from the start of the measurement to its end on any exercised port: an optic that drifts as it warms under load",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricOpticRxPowerMinDbm": {
		Name: "fabricOpticRxPowerMinDbm", Unit: UnitNone,
		Description:  "weakest lane receive power in dBm on the exercised ports at the end of the measurement (no light reads -40). SFF-8636 modules only: CMIS lane data is on a page the ioctl cannot address",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricOpticTxBiasMaxMa": {
		Name: "fabricOpticTxBiasMaxMa", Unit: UnitNone,
		Description:  "highest lane laser bias current in milliamps on the exercised ports at the end of the measurement. SFF-8636 modules only",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricOpticAlarms": {
		Name: "fabricOpticAlarms", Unit: UnitNone,
		Description:  "module alarms at the end of the measurement on the exercised ports: readings outside the module's own alarm thresholds plus the module's own latched alarm flags (SFF-8636 bytes 6-14, CMIS byte 9), which record an excursion the reading has since recovered from. Gate Equal 0",
		Aggregation:  AggMax,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricOpticWarnings": {
		Name: "fabricOpticWarnings", Unit: UnitNone,
		Description:  "module warnings, counted as fabricOpticAlarms counts alarms",
		Aggregation:  AggMax,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkErrorCountersRead": {
		Name: "linkErrorCountersRead", Unit: UnitNone,
		Description:  "how many of fabric-soak's port error counters were read, unsaturated, at both ends of the soak on every active rail of the client node. Evidence: when linkErrorEvents is n/a it says how much of the picture was missing, and a driver that exposes fewer counters shows up here instead of as a silently narrower sum",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"throttleEvents": {
		Name: "throttleEvents", Unit: UnitNone,
		Description:  "count of clock-throttle events observed during the test",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"throttledSamples": {
		Name: "throttledSamples", Unit: UnitNone,
		Description:  "count of individual samples in which the driver reported a CAPPING throttle reason; throttleEvents counts transitions into that state, so a part throttled once for the whole window scores 1 event and many samples, and the pair separates a brief excursion from a permanent cap",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"powerCapSamples": {
		Name: "powerCapSamples", Unit: UnitNone,
		Description:  "count of samples in which the software power cap was latched. Reported beside throttledSamples, which excludes it: sitting at the board power limit under real load is a healthy part, but a part capped for its whole window is worth seeing",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"throttleReasonsMask": {
		Name: "throttleReasonsMask", Unit: UnitNone,
		Description:  "the union of the driver's raw throttle-reason bits over the run, kept so a stored result can be re-classified later against a vendor's own bit definitions. It is not a quantity: it is a bitfield in decimal, arithmetic on it is meaningless, and it includes the idle bit — which is not a throttle at all — so `throttleReasonsMask Equal 0` fails any part that was briefly idle mid-window. Gate on throttledSamples instead",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	// DELIBERATELY NOT REGISTERED: the per-reason sample counters that accompany
	// the two above — gpuIdleSamples, swPowerCapSamples, hwSlowdownSamples,
	// hwThermalSlowdownSamples and the rest, one per bit of throttleReasonsMask.
	//
	// They are the mask's decomposition, published so a stored result can be
	// re-read without decoding a bitfield, and they are diagnostic in the
	// strictest sense: their meaning is the vendor's own enum rather than ours,
	// their magnitude scales with the configured sample interval so they are not
	// comparable across profiles, and everything an acceptance decision needs
	// from them is already in throttledSamples and throttleEvents. Registering a
	// name commits this project to it and to its unit permanently, and these are
	// the ones most likely to change shape when a second vendor's runner reports
	// a different set of reasons.
	//
	// Leaving them out is safe in the way the label metrics below are NOT,
	// because they are ordinary integers: a threshold on one evaluates and means
	// what it says, and is simply narrower than the aggregate. There is no
	// fails-closed trap here.
	//
	// It is not free, though, and the cost is deliberate.
	// verdict.ValidateThresholdsForKind reports an unregistered metric on a
	// kind whose runner this project ships, so an author who does gate on one is
	// told to register it. That is the right moment to ask: writing a threshold
	// is what promotes a name from incidental evidence to acceptance-deciding,
	// and registration is owed at that point rather than in advance of any
	// consumer. Until then these stay out, and the advice stays advice — it does
	// not block a run.
	"unsupportedReads": {
		Name: "unsupportedReads", Unit: UnitNone,
		Description:  "count of driver properties the runner asked for and was refused (the names are in nvmlUnsupported). It records how complete the probe's view was, and a non-zero count is NORMAL on a part that genuinely does not expose everything — GB10 refuses the power-limit reads — so gating on it condemns healthy hardware for its driver's silence, which is the same mistake as gating ECC counters on a part with no ECC",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Multi-device iteration ---------------------------------------------
	//
	// A Node verdict describes EVERY accelerator on the node, gated on the
	// worst (docs/dev/multi-device.md). The gated metric keeps its existing
	// name — sustainedClockPct is the worst device's — and these entries are
	// what say how many devices were behind it, which one it was, and how far
	// the best was from the worst. Nothing here adds a device dimension to a
	// name: a per-device table is an artifact, never a suffix.
	"deviceCount": {
		Name: "deviceCount", Unit: UnitNone,
		Description:  "how many accelerator devices the runner MEASURED — iterated over and folded into the gated figures. An acceptance gate: a fleet writes deviceCount Equal 8 so a pod handed one card of eight FAILS instead of certifying that card as the node. Under MIG it counts instances, not parts. Distinct from acceleratorCount, which is what the node's PCI bus HAS, and from devicesVisible, which is what the runtime showed the pod; supersedes the unregistered gpuCount, which is not aliased to it. Min across a segmented soak's windows: a device missing from ANY window is a device the soak did not burn in for its whole length, and the fewest-devices window is what the aggregate must show",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"devicesVisible": {
		Name: "devicesVisible", Unit: UnitNone,
		Description:  "how many accelerator devices the container runtime showed the pod. A multi-device runner prints it beside deviceCount, before applying its allocation budget from BURNIN_RESOURCE_LIMITS (a value above deviceCount is the leak: devices visible that were never allocated, which the runner reports as an Error rather than iterating past its budget). A runner that only SAW devices — a node-wide read-only probe such as host-health or dcgm-diag, or one that has not yet been converted to fold them — prints this and does not claim deviceCount at all. Evidence; what gpu_count became",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"devicesUnjudged": {
		Name: "devicesUnjudged", Unit: UnitNone,
		Description:  "how many allocated devices declared that the test does not apply to THEM — a MIG-enabled part a soak cannot attribute device-wide readings to, an integrated part whose memory is host RAM — while other devices on the board were measured and judged. The test is a Skip only when every device declares that; otherwise those devices are set aside rather than allowed to turn a measured board into a Skip, and this counts them. Printed whenever the run is not a Skip, 0 included. An acceptance gate: devicesUnjudged Equal 0 refuses a board judged in part. Max across a segmented soak's windows: a device set aside in ANY window was not judged for the whole soak",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"deviceWindowS": {
		Name: "deviceWindowS", Unit: UnitSeconds,
		Description:  "the load window ONE device actually got. Under sequential iteration it is durationRequestedS divided by deviceCount, so a 15-second clock window on an eight-GPU node is distinguishable from a 120-second one on a single-GPU part; under concurrent iteration it equals durationRequestedS. Evidence, not a gate: how long each device was loaded is context for the figures beside it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"worstDeviceIndex": {
		Name: "worstDeviceIndex", Unit: UnitNone,
		Description:  "the runtime index of the device behind the kind's attributed figure (AttributionSubject: sustainedClockPct for the soak family) — the device whose reading the device fold kept. Across a segmented soak it travels WITH that figure: it names the worst device of the window whose reading the aggregate kept, not of the last window. An error-retry re-runs a window and the retry's reading is the window's. per-device.json remains the full per-device table. Evidence: an index has no ordering a threshold could use",
		Aggregation:  AggAttribution,
		ThresholdUse: ThresholdUseEvidence,
	},
	"worstDevicePciBusId": {
		Name: "worstDevicePciBusId", Unit: UnitNone,
		Description:  "the PCI bus address of the device worstDeviceIndex names, so a consumer reading only metrics can dispatch an engineer to a slot. Travels with worstDeviceIndex across a segmented soak — both come from the same window, or the address would name a different slot from the index. pciBusId beside it keeps its existing meaning — the first device's — so its wire meaning on a single-device fleet does not move",
		Aggregation:  AggAttribution,
		ThresholdUse: ThresholdUseEvidence,
	},
	"deviceHomogeneous": {
		Name: "deviceHomogeneous", Unit: UnitNone,
		Description:  "\"true\" when every measured device reported the same product name and compute capability, \"false\" when the runner READ every identity and they differ. A positive establishment: an unreadable identity on one device is an omission and declares nothing. When false, every spread over an absolute figure is n/a, because a mixed board's spread reads as a fault on healthy hardware. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"deviceConcurrency": {
		Name: "deviceConcurrency", Unit: UnitNone,
		Description:  "the iteration mode the runner resolved: \"sequential\" (one device at a time, each given deviceWindowS) or \"all\" (every device at once for the full duration). Declared per kind by the runner and overridden by BURNIN_DEVICE_CONCURRENCY. A label; the number a consumer wants is deviceWindowS",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// The spreads: (max − min) / max × 100 across the devices of ONE window,
	// one name per measurand, formed by dropping the base metric's unit token
	// and keeping its identity. Max across windows because the worst window's
	// spread describes the board; a ceiling a fleet gates with LessThanOrEqual.
	// Deliberately the inverse of throughputConsistencyPct (a consistency is a
	// floor within one device across windows; a spread is a ceiling across
	// devices within one window). n/a on a single-device node, under MIG, and
	// on a heterogeneous board — a positive claim in each case — so a gate on
	// one must be RequiredIfMeasurable, and verdict.ValidateThresholdsForKind
	// reports a Required gate as Unsound. SpreadMetrics is the set.
	"sustainedClockSpreadPct": {
		Name: "sustainedClockSpreadPct", Unit: UnitPercent,
		Description:       "spread of sustainedClockPct across the node's devices in one window: (best − worst) / best × 100. One part holding 60% of rated clock beside seven holding 95% is a board with a fault that the worst-device floor may still clear. n/a on a single-device node, under MIG, and on a heterogeneous board — gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"gemmThroughputSpreadPct": {
		Name: "gemmThroughputSpreadPct", Unit: UnitPercent,
		Description:       "spread of achievedTflops across the node's devices in one window of the same GEMM at the same precision: (best − worst) / best × 100. n/a on a single-device node, under MIG, and on a heterogeneous board — gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"fmaThroughputSpreadPct": {
		Name: "fmaThroughputSpreadPct", Unit: UnitPercent,
		Description:       "spread of sustainedFmaThroughputTflops across the node's devices in one window of the same soak: (best − worst) / best × 100. Its own name rather than a shared throughput spread for the reason sustainedFmaThroughputTflops is not sustainedThroughputTflops. n/a on a single-device node, under MIG, and on a heterogeneous board — gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"hostToDeviceBandwidthSpreadPct": {
		Name: "hostToDeviceBandwidthSpreadPct", Unit: UnitPercent,
		Description:       "spread of hostToDeviceBandwidthGBs across the node's devices in one window: (best − worst) / best × 100. A device on a PCIe link that trained narrow reads low here while the worst-device floor may still clear. n/a on a single-device node, under MIG, and on a heterogeneous board — gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},

	// --- Test-execution counters --------------------------------------------
	"diagTestsFailed": {
		Name: "diagTestsFailed", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of individual diagnostic subtests that returned a failure; zero alongside a non-zero runner exit means the suite could not run rather than that the hardware failed",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// rvs-diag's mem module counts errors per device and derives its own pass
	// from errors == 0. Device memory, so deliberately not memoryErrors (host
	// memory, from stressapptest). The runner prints the key only when every
	// mem record carried a readable count, and omits it otherwise, so a gate
	// on it fails closed on a run that did not measure rather than passing on
	// a zero nobody read.
	"deviceMemoryErrors": {
		Name: "deviceMemoryErrors", Unit: UnitNone,
		Description:  "count of errors the ROCm Validation Suite memory test (mem) found in device memory, summed over every device it tested; host memory errors are memoryErrors",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The count DCGM's own suite reports as WARNED — an observation that did
	// not cross DCGM's failure line. Registered as Acceptance because the
	// decision belongs to the profile: the runner deliberately does not promote
	// a warning to a failure, so without a gateable name a warning passes the
	// node by default and nothing anywhere notices (#323). A site that treats
	// warnings as advisory simply does not gate it.
	"testsWarned": {
		Name: "testsWarned", Unit: UnitNone,
		Description:  "count of diagnostic subtests that reported a warning rather than a failure; the runner does not promote these to a failure, so gate this to act on them. diag_warn_findings carries what they said",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The two DCGM level-4 plugins, reported under their own names (#659). The
	// runner otherwise holds no plugin list, and the tallies above cannot tell
	// "pulse_test passed" from "pulse_test never ran": a level that fell back to
	// 3, or an allowlist that gated the plugin off, leaves diagTestsFailed at 0
	// either way. These say which. *Passed is a 0/1 flag the runner OMITS when
	// DCGM reported no result for the plugin, so a Required gate Equal 1 fails
	// closed on a run that never attempted it. Min, because the worst window
	// describes the part: a segmented run in which one segment's memtest failed
	// must not average into a pass. *Result is the outcome as a word, so it is
	// Evidence.
	"diagPulseTestPassed": {
		Name: "diagPulseTestPassed", Unit: UnitNone,
		Description:  "1 when DCGM's pulse_test plugin (dcgmi diag level 4) passed on every GPU DCGM reported for it, 0 when DCGM reported any other outcome for it (fail, warn, skip, not run), including a skip on some GPUs and a pass on the rest. Omitted when the document has no pulse_test result at all, so a Required gate Equal 1 fails closed on a run that never attempted it. diagPulseTestResult says which outcome",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"diagPulseTestResult": {
		Name: "diagPulseTestResult", Unit: UnitNone,
		Description:  "outcome of DCGM's pulse_test plugin over every GPU it ran on: pass, fail, warn, skip or not_run (the worst wins, and a skip on any GPU outranks a pass on the others; a failure whose findings were all node settings reads not_run). A LABEL, so Evidence: gate diagPulseTestPassed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"diagMemtestPassed": {
		Name: "diagMemtestPassed", Unit: UnitNone,
		Description:  "1 when DCGM's memtest plugin (dcgmi diag level 4) passed on every GPU DCGM reported for it, 0 when DCGM reported any other outcome for it (fail, warn, skip, not run), including a skip on some GPUs and a pass on the rest. Omitted when the document has no memtest result at all, so a Required gate Equal 1 fails closed on a run that never attempted it. diagMemtestResult says which outcome",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"diagMemtestResult": {
		Name: "diagMemtestResult", Unit: UnitNone,
		Description:  "outcome of DCGM's memtest plugin over every GPU it ran on: pass, fail, warn, skip or not_run (the worst wins, and a skip on any GPU outranks a pass on the others; a failure whose findings were all node settings reads not_run). A LABEL, so Evidence: gate diagMemtestPassed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"iterationsCompleted": {
		Name: "iterationsCompleted", Unit: UnitNone,
		Description:  "count of stress iterations the runner completed; a soak that completes far fewer than expected did less work than its duration suggests",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"samplesTaken": {
		Name: "samplesTaken", Unit: UnitNone,
		Description:  "count of measurement samples the probe collected during its window; it bounds how much evidence the derived statistics rest on, and its magnitude is set by the configured sample interval rather than by the part",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"loadLaunches": {
		Name: "loadLaunches", Unit: UnitNone,
		Description:  "count of load-kernel launches issued during the measured window; the runner sizes each launch to a fixed wall time on the part in front of it, so this lands near the same figure on a healthy and a wedged part alike and says nothing about either — elapsedS is the metric that says the window ran",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"loadThreads": {
		Name: "loadThreads", Unit: UnitNone,
		Description:  "total CUDA threads the load was launched with, derived from the part's SM count; it records how the probe sized itself to the device, which makes a throughput figure reproducible and is not a property of the device's health",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"loadItersPerLaunch": {
		Name: "loadItersPerLaunch", Unit: UnitNone,
		Description:  "inner-loop iterations per load-kernel launch, chosen by calibrating against the live part so each launch takes a fixed wall time; it is an artefact of that calibration — a slower part gets a smaller number by design — so it explains the load rather than judging the part",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Identity, configuration and classification LABELS -------------------
	//
	// Every metric below is registered because its value is NOT A NUMBER, and a
	// threshold is evaluated by parsing the value as a float64. Unregistered,
	// each of these would sail through an authoring-time lint — valid grammar,
	// no unit suffix, open-world SafeToThresholdOn — and then fail closed on
	// every node in the fleet forever, reading as a hardware verdict on healthy
	// hardware. Registering them as Evidence is what makes the linter refuse the
	// gate instead. See the "Why a metric with no number in it is registered at
	// all" note above.
	//
	// The runner's own exit code is what decides a node on these findings: a
	// wedge is a clockprobe exit 1 with the classification in the message. A
	// profile does not need — and cannot have — a threshold to reach the same
	// verdict.
	"tcpTestInterface": {
		Name: "tcpTestInterface", Unit: UnitNone,
		Description:  "the interface the TCP baseline actually loaded. Recorded because the management-path guard's decision is only auditable if the answer is in the result: a number with no interface beside it cannot be checked against the node's topology later",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tcpMgmtInterface": {
		Name: "tcpMgmtInterface", Unit: UnitNone,
		Description:  "the interface carrying this node's default route, which the guard treats as the management path and refuses to load. Reported alongside tcpTestInterface so a reader can see the two were different",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pciAddresses": {
		Name: "pciAddresses", Unit: UnitNone,
		Description:  "PCI slots of the node's accelerators, comma-joined in slot order (\"0000:01:00.0,0000:02:00.0\"). What an engineer walking to the rack needs",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pciVendorIds": {
		Name: "pciVendorIds", Unit: UnitNone,
		Description:  "PCI vendor IDs as the devices report them (\"0x10de\"). Ground truth in a way a label is not: readable on a node with no device plugin, no NFD and no labels at all",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pciDeviceIds": {
		Name: "pciDeviceIds", Unit: UnitNone,
		Description:  "PCI device IDs as the devices report them, in the same order as pciAddresses",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorVendors": {
		Name: "acceleratorVendors", Unit: UnitNone,
		Description:  "distinct accelerator vendors on the node, resolved from PCI vendor IDs where this project has a name for one and left as the raw hex ID where it does not. A LABEL: gating on it fails a node for being the vendor it is, which is a targeting decision belonging in a node selector",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorModels": {
		Name: "acceleratorModels", Unit: UnitNone,
		Description:  "what pkg/hwcatalog says each accelerator is, by its PCI vendor:device ID, in the same order as pciAddresses. \"unknown\" in a device's position means the catalog does not hold that ID: it is never resolved from a family or a neighbouring ID. A LABEL, so Evidence",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorArchTargets": {
		Name: "acceleratorArchTargets", Unit: UnitNone,
		Description:  "the compiler target pkg/hwcatalog gives for each accelerator (sm_* or gfx*), in the same order as pciAddresses; \"unknown\" where the catalog does not hold the ID or does not know its target. A LABEL, so Evidence",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorDrivers": {
		Name: "acceleratorDrivers", Unit: UnitNone,
		Description:  "kernel modules bound to the node's accelerators. OMITTED entirely when nothing is bound, because a device the kernel sees and no driver claims is the shape of a node whose plugin never came up — and an empty value would read as absent information rather than an absent driver",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"diskIoPath": {
		Name: "diskIoPath", Unit: UnitNone,
		Description:  "the directory a storage test measured. A label: recorded because a throughput figure with no path beside it cannot be checked against the node's topology later — measuring a container overlay and measuring an NVMe produce the same-shaped number",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuName": {
		Name: "gpuName", Unit: UnitNone,
		Description:  "the accelerator's product name as the driver reports it (\"NVIDIA GB10\"). A label, not a measurement: no comparison against it is arithmetic, and identity is a fleet-inventory question rather than an acceptance one — target a heterogeneous fleet with node selectors, not with a threshold",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"computeCap": {
		Name: "computeCap", Unit: UnitNone,
		Description:  "the CUDA compute capability the device reports, as major.minor (\"12.1\"). It is a VERSION, not a quantity, and the resemblance is the trap: compared as a decimal, 12.1 and 12.10 are the same value and any ordering that looks right does so by coincidence of notation. A runner that cares about capability decides it in the runner, where the two components are compared separately",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pciBusId": {
		Name: "pciBusId", Unit: UnitNone,
		Description:  "the device's PCI bus address, recorded so a verdict can be tied to a physical slot when a node holds several parts; an address, with no ordering a threshold could use",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"driverVersion": {
		Name: "driverVersion", Unit: UnitNone,
		Description:  "the NVIDIA driver version string (\"580.82.09\"). A three-component version does not parse as a float at all, so a gate on it fails closed on every node; driver-version policy belongs in a fleet's node labels and admission rules, not in a hardware acceptance verdict",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"builtCudaArch": {
		Name: "builtCudaArch", Unit: UnitNone,
		Description:  "the nvcc arch target this runner IMAGE was compiled for (\"sm_121a\"), printed by the runner so a stored result names the image that produced it. A property of the image that was pinned rather than of the part it landed on, and the runner already reports a mismatch itself as an Error naming the fix",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"forcedComputeCap": {
		Name: "forcedComputeCap", Unit: UnitNone,
		Description:  "the compute capability a FAULT-INJECTION build of compute-smoke or gemm-sweep pretended the device reported (\"9.0\"). Only a hand-built binary compiled with the test-only BURNIN_*_FORCE_CC_* macros prints it, and no Dockerfile may define them; its presence marks every verdict in the result as fabricated for a test",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"migMode": {
		Name: "migMode", Unit: UnitNone,
		Description:  "whether MIG partitioning is enabled on the device (\"enabled\"/\"disabled\"; host-health also reports \"unsupported\" for a part with no MIG, and the distinct values joined by + for a board whose parts disagree, \"disabled+enabled\"). A configuration state expressed as a word; a runner whose measurement is unattributable under MIG skips (exit 2) on its own, and host-health refuses to judge a node in a MIG mode the profile did not declare in BURNIN_ACCELERATOR_MODES",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"ccMode": {
		Name: "ccMode", Unit: UnitNone,
		Description:  "the node's confidential-computing state as the driver reports it (\"on\"/\"off\"/\"devtools\"). OMITTED where the driver could not say, never assumed off. A LABEL: declaring the CC mode a profile accepts is BURNIN_ACCELERATOR_MODES's job, and host-health refuses to judge a node in an undeclared one, because every host-device transfer under CC is bounced through encrypted buffers",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"virtualizationMode": {
		Name: "virtualizationMode", Unit: UnitNone,
		Description:  "how the accelerators are virtualised: none|passthrough|vgpu|hostvgpu|hostvsga; a node whose devices disagree prints every value joined by +. Pass-through hands a guest the whole device; every other mode shares it, so host-health refuses to judge one the profile did not declare in BURNIN_ACCELERATOR_MODES. A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"computePartition": {
		Name: "computePartition", Unit: UnitNone,
		Description:  "the AMD compute partition mode read from sysfs: spx|dpx|tpx|qpx|cpx, joined by + where the parts disagree. Outside SPX one part enumerates as several devices, so a per-device verdict no longer describes a part. A LABEL; declared through BURNIN_ACCELERATOR_MODES, not a threshold",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"memoryPartition": {
		Name: "memoryPartition", Unit: UnitNone,
		Description:  "the AMD memory partition (NPS) mode read from sysfs: nps1|nps2|nps3|nps4|nps6|nps8, joined by + where the parts disagree. Outside NPS1 a device's memory is split into NUMA domains and a bandwidth figure describes one of them. A LABEL; declared through BURNIN_ACCELERATOR_MODES, not a threshold",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorComputePartitions": {
		Name: "acceleratorComputePartitions", Unit: UnitNone,
		Description:  "fingerprint-probe: each accelerator's compute partition mode from sysfs (\"cpx,cpx\"), aligned with pciAddresses; \"none\" for a part with no partition file, \"unknown\" for one that could not be read. Omitted when no part has one. A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorMemoryPartitions": {
		Name: "acceleratorMemoryPartitions", Unit: UnitNone,
		Description:  "fingerprint-probe: each accelerator's memory partition (NPS) mode from sysfs (\"nps4,nps4\"), aligned with pciAddresses, with the same placeholders as acceleratorComputePartitions. A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorVirtualFunctions": {
		Name: "acceleratorVirtualFunctions", Unit: UnitNone,
		Description:  "fingerprint-probe: how many of the accelerators the PCI bus reports are SR-IOV virtual functions (a physfn link in sysfs). Evidence of a node whose cards are carved up for virtual machines",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorSriovVfsEnabled": {
		Name: "acceleratorSriovVfsEnabled", Unit: UnitNone,
		Description:  "fingerprint-probe: total sriov_numvfs across the accelerators' physical functions — VFs the host has enabled. Non-zero on a vGPU or MxGPU host",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"deviceParts": {
		Name: "deviceParts", Unit: UnitNone,
		Description:  "how many PHYSICAL parts the devices a runner folded are slices of, printed only when that is fewer than deviceCount — under AMD CPX (or DPX/TPX/QPX) and NVIDIA MIG several runtime devices report one PCI bus id. deviceCount then counts partitions, and every spread is n/a. Evidence: whether a partitioned fleet is acceptable is the profile's spec.acceleratorModes",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"acceleratorModesUndeclared": {
		Name: "acceleratorModesUndeclared", Unit: UnitNone,
		Description:  "every observed accelerator mode the profile did not declare in BURNIN_ACCELERATOR_MODES, as dimension:value (\"mig:enabled,cc:on\"). Present only when host-health refused to certify the node — the run is then an Error, never a pass. A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvmlUnsupported": {
		Name: "nvmlUnsupported", Unit: UnitNone,
		Description:  "comma-separated names of the driver properties the runner asked for and was refused, recorded rather than substituted so an unsupported read can never be mistaken for a measured value. A list; unsupportedReads is its count, and neither is safe to gate on (see that entry)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"configWarnings": {
		Name: "configWarnings", Unit: UnitNone,
		Description:  "semicolon-separated notes about configuration the runner adjusted or could not honour, so a result carries the reason it did not run exactly as asked. Free-form prose, and a gate on it can only fail",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"throttleReasons": {
		Name: "throttleReasons", Unit: UnitNone,
		Description:  "comma-separated names of the throttle reasons the driver latched during the run (\"none\" when it latched nothing) — the human-readable form of throttleReasonsMask. A list of labels; gate on throttledSamples for \"was it throttled at all\"",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"throttleClassification": {
		Name: "throttleClassification", Unit: UnitNone,
		Description:  "why the runner believes the clock fell short: one of none|thermal|powerCap|applicationClocks|unknown. This is an ATTRIBUTION, and a label — it exists to send an engineer to a cable or to a cooling path rather than to a die, and the runner has already failed the node itself when it is anything but none. Gate the clock (sustainedClockPct) and read this to find out why",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"ncclTransport": {
		Name: "ncclTransport", Unit: UnitNone,
		Description: "which transport NCCL actually selected for a collective: one of " +
			"nvlink|p2p|shm|rdma|tcp|net (p2p is a P2P path NCCL's topology did not type as NVLink; rdma is NET/IB, tcp is NET/Socket, net an unrecognised NET plugin). Logged at Node, Pair and Group scope. BEST-EFFORT and self-omitting, not a probe result: it is read from " +
			"NCCL_DEBUG=INFO's own log text rather than from anything this runner measured directly, so an " +
			"NCCL upgrade that changes its wording makes this label simply absent from a future run rather than " +
			"wrong — it can never become a hardware verdict, because it is Evidence and nothing in this project " +
			"gates on it. It answers the question an intra-node run raises that a cross-node one never does: did " +
			"the collective cross NVLink, or silently fall back to something slower within the same box",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"ncclTransportMatches": {
		Name: "ncclTransportMatches", Unit: UnitNone,
		Description: "1 when the transport NCCL actually used (ncclTransport) is the one the profile expected via " +
			"BURNIN_NCCL_EXPECT_TRANSPORT (nvlink, rdma, tcp, p2p, shm, or fabric meaning any NIC path), 0 when it differs. " +
			"Emitted only when the profile set an expectation AND the transport could be read from NCCL's log; " +
			"otherwise ABSENT, and a threshold on an absent metric fails closed, so an unreadable log can never " +
			"pass an NVLink-versus-fabric gate. Gate with Equal 1",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pdWedgeSuspected": {
		Name: "pdWedgeSuspected", Unit: UnitNone,
		Description:  "whether the run matched the power-delivery wedge signature — slow, cool, and not thermally throttled: one of true|false|unknown. Deliberately TRI-STATE and therefore a label, not a boolean: without a temperature a wedge cannot be told from a thermal throttle, and \"we could not tell\" must not collapse into \"false\" and read as an all-clear. The runner fails the node on this itself; a threshold cannot express the three states and fails closed on all of them",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"idleClockLockSuspected": {
		Name: "idleClockLockSuspected", Unit: UnitNone,
		Description:  "whether the run matched the amdgpu idle-clock-lock signature — slow, cool, and busy (ROCm issue #5750): one of true|false|unknown. Tri-state for the same reason pdWedgeSuspected is: without a temperature the lock cannot be told from a thermal throttle, and without a utilization reading \"busy while slow\" cannot be established — neither unknown may read as an all-clear. The runner fails the node on the clock floor itself; a threshold cannot express the three states",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gfxTarget": {
		Name: "gfxTarget", Unit: UnitNone,
		Description:  "the AMD accelerator's compute target as HIP reports it (\"gfx1151\"). A label with the same standing as gpuName: identity is a fleet-inventory question, never a threshold",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"clockFloorBasis": {
		Name: "clockFloorBasis", Unit: UnitNone,
		Description:  "which floor the run was judged against, general|thermal, naming the reason clockFloorAppliedPct is what it is; a label recording the runner's own decision",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Pulse mode (power-swing, BURNIN_POWER_SWING_MODE=pulse) -------------
	//
	// Millisecond load steps on every device of a node at once, on a shared
	// grid. The fault counters are ACCEPTANCE: each counts an event the step
	// provoked (a device lost, an Xid naming a device under test, an
	// uncorrectable ECC error, the platform lowering the power cap, a hardware
	// slowdown or power brake asserting), the runner itself fails on any of
	// them, and Equal 0 needs no fleet baseline. Everything else is EVIDENCE:
	// the step timing describes the test, and NVML's averaged power cannot
	// resolve a millisecond edge, so no power figure here is a gate. See
	// runners/power-swing/pulse_train.cuh.
	"powerSwingMode": {
		Name: "powerSwingMode", Unit: UnitNone,
		Description:  "which power-swing mode ran, soak|pulse; emitted by pulse mode only (the soak mode predates it and prints nothing). A label recording the run's configuration",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pulseSync": {
		Name: "pulseSync", Unit: UnitNone,
		Description:  "where pulse mode's step grid was anchored: node (CLOCK_MONOTONIC, this node alone) shared-clock (BURNIN_SYNC_START_UNIX_NS on CLOCK_REALTIME, in phase with every node given the same start), or group-barrier (a Group-scope rank released by the group's start barrier, see syncBarrierSkewBoundMs). A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pulsePeriodMs": {
		Name: "pulsePeriodMs", Unit: UnitMilliseconds,
		Description:  "the configured pulse period, one idle->full->idle step, echoed before the run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pulseDutyPct": {
		Name: "pulseDutyPct", Unit: UnitPercent,
		Description:  "the configured share of each pulse period spent at full load, echoed before the run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pulseSteps": {
		Name: "pulseSteps", Unit: UnitNone,
		Description:  "load steps completed by EVERY device (the minimum over devices; all devices step on one grid). A windowed count, summed across segments",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMin,
	},
	"pulseMissedSteps": {
		Name: "pulseMissedSteps", Unit: UnitNone,
		Description:  "grid steps skipped because the host reached the edge more than half an on-phase late, summed over devices; nonzero means the achieved edge rate is below the configured one",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineSum,
	},
	"pulseEdgesPerSecond": {
		Name: "pulseEdgesPerSecond", Unit: UnitNone,
		Description:  "achieved load edges per second (two per completed step) from the first grid edge to the end of the last completed step — the configured rate less missed steps",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMin,
	},
	"pulseStepLagMaxMs": {
		Name: "pulseStepLagMaxMs", Unit: UnitMilliseconds,
		Description:  "the latest any device launched a step after its grid edge, host-side. Every device targets the same edges, so this also bounds the skew between devices. Includes the step after each NVML sample, whose reads can delay the next edge at short periods",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMax,
	},
	"pulseStepLagMeanMs": {
		Name: "pulseStepLagMeanMs", Unit: UnitMilliseconds,
		Description:  "mean host-side launch lateness against the grid edge, over every device's completed steps",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMax,
	},
	"pulsePowerOnW": {
		Name: "pulsePowerOnW", Unit: UnitWatts,
		Description:  "node board power late in the on-phase, summed over devices, as NVML reports it. NVML averages over a window longer than a millisecond phase on most parts, so this understates the on-phase draw at short periods",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineSum,
	},
	"pulsePowerOffW": {
		Name: "pulsePowerOffW", Unit: UnitWatts,
		Description:  "node board power late in the off-phase, summed over devices, as NVML reports it; the same averaging caveat as pulsePowerOnW",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineSum,
	},
	"pulsePowerDeltaW": {
		Name: "pulsePowerDeltaW", Unit: UnitWatts,
		Description:  "pulsePowerOnW minus pulsePowerOffW: the node's power step as NVML sees it. A LOWER BOUND on the real step, shrinking toward zero as the period falls below the driver's averaging window; the real edge needs a PSU or BMC power log. n/a where the part reports no power",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineSum,
	},
	"pulsePowerDeltaMinDeviceW": {
		Name: "pulsePowerDeltaMinDeviceW", Unit: UnitWatts,
		Description:  "the smallest single-device on-minus-off power. Near zero on one device while others swing means that device is not taking the step",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMin,
	},
	"pulsePowerStepW": {
		Name: "pulsePowerStepW", Unit: UnitWatts,
		Description:  "the smallest single-device on-minus-off power step, read from NVML's instantaneous power field (NVML_FI_DEV_POWER_INSTANT) at the same sample points as pulsePowerOnW. Unlike pulsePowerDeltaW it is not the driver's ~1 s average, which reads the same in both phases of a millisecond swing. n/a where any device's driver has no instantaneous power field: the step is then unmeasurable, never the averaged figure, so a Required gate fails rather than passing a swing nobody saw",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
		Combination:  CombineMin,
	},
	"pulseMinClockPct": {
		Name: "pulseMinClockPct", Unit: UnitPercent,
		Description:  "the lowest SM clock sampled during an on-phase on any device, as a percentage of rated boost",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMin,
	},
	"pulseLostDevices": {
		Name: "pulseLostDevices", Unit: UnitNone,
		Description:  "devices that NVML reported lost or needing a reset during the load steps. The runner fails on any; Equal 0",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
		Combination:  CombineSum,
	},
	"pulseCudaErrors": {
		Name: "pulseCudaErrors", Unit: UnitNone,
		Description:  "CUDA errors that stopped a device's steps with nothing corroborating a hardware fault (no lost device, no attributed Xid). The runner reports these as Error, never Fail: a driver or runtime fault looks the same from inside the process",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineSum,
	},
	"pulseXidEvents": {
		Name: "pulseXidEvents", Unit: UnitNone,
		Description:  "kernel-log Xid events whose PCI address names a device under test, from process start to the end of the steps. Omitted when /dev/kmsg is not readable. The runner fails on any; Equal 0",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
		Combination:  CombineSum,
	},
	"pulseXidUnattributed": {
		Name: "pulseXidUnattributed", Unit: UnitNone,
		Description:  "kernel-log Xid events in the same window that name no device under test, or no device at all; another tenant's fault is not this node's verdict",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineSum,
	},
	"pulseEccUncorrected": {
		Name: "pulseEccUncorrected", Unit: UnitNone,
		Description:  "uncorrectable volatile ECC errors counted during the load steps, summed over devices. n/a on a part with no ECC subsystem (GB10); omitted where ECC is switched off or unreadable. The runner fails on any; Equal 0",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
		Combination:  CombineSum,
	},
	"pulsePowerCapDrops": {
		Name: "pulsePowerCapDrops", Unit: UnitNone,
		Description:  "times a device's enforced power limit fell below its idle value during the steps: the platform (BMC, PSU policy) capping the board in response. n/a where the part reports no power limit (GB10). The runner fails on any; Equal 0",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
		Combination:  CombineSum,
	},
	"pulseHwSlowdownEvents": {
		Name: "pulseHwSlowdownEvents", Unit: UnitNone,
		Description:  "times a hardware-slowdown or hardware-power-brake throttle bit asserted during the steps that was not asserted at idle before them, counted on each rising edge. Software power capping is not counted: a healthy part sits at its cap. n/a where throttle reasons are unsupported. The runner fails on any; Equal 0",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
		Combination:  CombineSum,
	},

	// --- Group start barrier (power-swing pulse mode at Group scope) --------
	//
	// Every rank of a Group-scope pulse run meets at a start barrier once its
	// devices are idle, the root measures each rank's clock against its own,
	// and releases them all at one instant on each rank's own clock. These
	// say how well that worked. EVIDENCE: the bound depends on the network
	// between the nodes, not on the hardware under test. The group-wide
	// figures come from the root alone (Collective); the wait is every rank's
	// (Max). See runners/common/rack_barrier.h.
	"syncBarrierRanks": {
		Name: "syncBarrierRanks", Unit: UnitNone,
		Description:  "ranks that met at the Group start barrier, the root included; reported by the root, which released none until all had arrived",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineCollective,
	},
	"syncBarrierSkewBoundMs": {
		Name: "syncBarrierSkewBoundMs", Unit: UnitMilliseconds,
		Description:  "upper bound on the start skew between ANY two ranks of the group: the two largest per-rank clock-offset bounds (half the best ping round trip each) added together. Measured, not assumed from the time daemon. Host-side step lateness (pulseStepLagMaxMs) comes on top",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineCollective,
	},
	"syncBarrierClockOffsetMaxMs": {
		Name: "syncBarrierClockOffsetMaxMs", Unit: UnitMilliseconds,
		Description:  "the largest wall-clock offset the root measured between itself and any rank: the misalignment a stamped epoch would have had, which the barrier corrected",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineCollective,
	},
	"syncBarrierWaitMs": {
		Name: "syncBarrierWaitMs", Unit: UnitMilliseconds,
		Description:  "time a rank spent at the start barrier waiting for the rest of the group (scheduling, image pulls, device setup on the slowest rank)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMax,
	},

	// --- Rack alignment (power-swing pulse mode, #686) ----------------------
	//
	// Each node says when its step train began and ended and what its devices
	// peaked at; the Group fold turns the onsets into one spread, and the
	// operator lines the window up against the power shelf's own out-of-band
	// readings (redfish-oob) at the end of the run. EVIDENCE: nobody has
	// measured a rack's alignment yet, so there is no number to gate on. A site
	// that has one sets it in the BurnInRun annotation
	// burnin.glimmer.ai/rack-pulse-alignment, and then a figure that cannot be
	// computed is unjudged (the result is an Error), never a pass. See
	// pkg/rackpulse.
	"pulseOnsetLagMs": {
		Name: "pulseOnsetLagMs", Unit: UnitMilliseconds,
		Description:  "how long after the grid anchor this node's step train began: the latest of its devices' first launches, against the shared start (the Group barrier's or BURNIN_SYNC_START_UNIX_NS) or, on a node-local grid, its own first edge. Across a Group the latest rank's figure",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMax,
	},
	"pulseOnsetSpreadMs": {
		Name: "pulseOnsetSpreadMs", Unit: UnitMilliseconds,
		Description:  "the rack-level alignment of a Group-scope pulse run: the latest rank's pulseOnsetLagMs minus the earliest's. Computed by the Group fold only when EVERY rank reported an onset; omitted otherwise. Each onset is on its rank's own clock against the start the barrier gave that clock, so syncBarrierSkewBoundMs is the uncertainty on top",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineCollective,
	},
	"pulseWindowStartUnixMs": {
		Name: "pulseWindowStartUnixMs", Unit: UnitMilliseconds,
		Description:  "when this node's first load step launched, in milliseconds since the Unix epoch on the node's wall clock. Across a Group the earliest rank's; the window the shelf readings are matched to",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMin,
	},
	"pulseWindowEndUnixMs": {
		Name: "pulseWindowEndUnixMs", Unit: UnitMilliseconds,
		Description:  "when this node's last completed load step ended, in milliseconds since the Unix epoch on the node's wall clock. Across a Group the latest rank's",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineMax,
	},
	"pulsePowerPeakW": {
		Name: "pulsePowerPeakW", Unit: UnitWatts,
		Description:  "the node's peak on-phase power as its own devices report it: each device's highest on-phase sample, summed over devices (NVML board power, or amdgpu hwmon). Across a Group the sum over ranks, which is what the shelf's peak is compared with. The same averaging caveat as pulsePowerOnW. Omitted unless every device reported a sample",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
		Combination:  CombineSum,
	},
	"rackPulseShelfPeakW": {
		Name: "rackPulseShelfPeakW", Unit: UnitWatts,
		Description:  "the highest power-shelf reading the run's redfish-oob tests took inside the Group pulse window (pulseWindowStartUnixMs to pulseWindowEndUnixMs), each distinct shelf's highest summed. Set by the operator at the end of the run; omitted when no shelf reading fell inside the window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"rackPulseShelfToNodePeakPct": {
		Name: "rackPulseShelfToNodePeakPct", Unit: UnitPercent,
		Description:  "rackPulseShelfPeakW as a percentage of pulsePowerPeakW (the sum of the nodes' own peaks). Well under 100 means the shelf did not see the step the nodes report (a poll between steps, or nodes that did not step together); well over it is the rest of each tray (CPUs, fans, conversion loss) the nodes cannot see. Evidence: nobody has measured the healthy range",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"rackPulseShelfSamples": {
		Name: "rackPulseShelfSamples", Unit: UnitNone,
		Description:  "power-shelf readings that fell inside the Group pulse window. Redfish is polled every few seconds, so this is a handful at most and none of them resolves a millisecond step",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"rackPulseAlignment": {
		Name: "rackPulseAlignment", Unit: UnitNone,
		Description:  "the operator's reading of the rack alignment figures, one of evidence-only|pass|fail|unjudged. evidence-only: every figure was computed and no threshold is configured. unjudged: a figure could not be computed (no shelf reading in the window, an onset missing); with a threshold configured the result is then an Error, never a pass. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Duty cycle (power-swing) -------------------------------------------
	//
	// power-swing shares thermal-soak's and gpu-burn's engine but alternates
	// the load on a period instead of holding it, and reports what happened in
	// the seconds right after each ramp — a VRM or PSU that cannot keep up with
	// a fast load step shows up here, not in a sustained soak's own sampling.
	// Every metric below is EVIDENCE, not Acceptance: nobody has yet watched a
	// real power-delivery transient on this project's own fleet, so there is no
	// calibrated floor or ceiling to gate on. See
	// runners/power-swing/power_swing.cu's header comment.
	"swingTransitions": {
		Name: "swingTransitions", Unit: UnitNone,
		Description:  "count of OFF->ON duty-cycle transitions (ramps) completed during the test — context for the other swing_* figures: two throttle events in ten ramps is a different finding from two in a thousand. A WINDOWED count, like iterationsCompleted: a segmented soak's segments each contribute the transitions THEY saw, and the total is their sum — which is also why the device fold beneath it is Once rather than Sum, since every device on one node follows the identical wall-clock schedule and would otherwise be double-counted",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"swingWorstPostRampClockPct": {
		Name: "swingWorstPostRampClockPct", Unit: UnitPercent,
		Description:  "the LOWEST instantaneous SM clock, as a percentage of rated boost, seen inside ANY post-ramp window across the whole run — the figure a VRM that cannot slew fast enough shows up in. Omitted when no ramp sample was taken or the rated clock could not be read",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseEvidence,
	},
	"swingPeakRampPowerW": {
		Name: "swingPeakRampPowerW", Unit: UnitWatts,
		Description:  "the HIGHEST instantaneous board power seen inside ANY post-ramp window across the whole run — the figure a PSU that sags rather than surges under a fast load step would instead show as a DIP; published alongside swingWorstPostRampClockPct so a reader can tell the two apart. Omitted when no ramp sample with a working power read was taken",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"swingNewThrottleEvents": {
		Name: "swingNewThrottleEvents", Unit: UnitNone,
		Description:  "count of post-ramp windows during which a throttle-reason bit appeared that was NOT already latched during the steady OFF phase immediately before it — a reason that shows up specifically at the moment of the ramp, rather than one already present beforehand. Omitted on a device whose throttle reasons could never be read at all, exactly as throttleEvents is",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	// A LABEL, registered under the same duty as pdWedgeSuspected and
	// throttleReasons just above it: the comma-joined human-readable names of
	// the bits swingNewThrottleEvents counts, from the SAME kReasonBits table
	// throttleReasons already renders — reused, not reinvented. Unregistered it
	// would still parse the authoring-time lint (valid grammar, no unit
	// suffix), and then fail closed on every node forever the moment somebody
	// gated on it, reading as a hardware verdict on healthy hardware — the
	// exact trap the "first-party label metric" rule exists to prevent.
	"swingNewThrottleReasons": {
		Name: "swingNewThrottleReasons", Unit: UnitNone,
		Description:  "comma-separated names of the throttle reasons that appeared during a ramp and were not already latched beforehand (\"none\" when none did) — the human-readable form of what swingNewThrottleEvents counts. A list of labels; gate on swingNewThrottleEvents for \"did a new reason appear at all\", not that this project recommends gating on either — see the section header",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	// --- Rack synchronisation (power-swing, #686) ---------------------------
	//
	// When the operator stamps a shared wall-clock schedule into every pod of a
	// power-swing test, each node steps its load on that grid and reports how
	// well it did. EVIDENCE for the same reason as the block above: nobody has
	// yet run a synchronised rack, so there is no calibrated bound to gate on.
	"syncSteps": {
		Name: "syncSteps", Unit: UnitNone,
		Description:  "count of OFF->ON steps this node took against the shared schedule — the denominator for syncStepLagMaxMs and syncStepLagMeanMs. A WINDOWED count, like swingTransitions",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"syncStepLagMaxMs": {
		Name: "syncStepLagMaxMs", Unit: UnitMilliseconds,
		Description:  "the LATEST any step landed after its scheduled edge, measured on this node's own clock by the runner's poll loop — host-side lateness only. Cross-node alignment is this PLUS the clock error in syncClockMaxErrorMs; a node cannot measure its offset from its peers without talking to them, and the design deliberately does not. Omitted when no step was taken",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"syncStepLagMeanMs": {
		Name: "syncStepLagMeanMs", Unit: UnitMilliseconds,
		Description:  "the mean lateness of this node's steps against their scheduled edges (see syncStepLagMaxMs). Across devices and across segments it takes the WORST, since a mean of means would need counts this name does not carry",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"syncClockEstErrorMs": {
		Name: "syncClockEstErrorMs", Unit: UnitMilliseconds,
		Description:  "the wall-clock error the host's time daemon ESTIMATES, as published to the kernel (adjtimex esterror) — the daemon's claim, not a measurement; linuxptp's phc2sys publishes zero while synchronised. n/a when the kernel reports the clock unsynchronised, omitted when it could not be read",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"syncClockMaxErrorMs": {
		Name: "syncClockMaxErrorMs", Unit: UnitMilliseconds,
		Description:  "the upper bound on the wall-clock error the host's time daemon publishes to the kernel (adjtimex maxerror); same provenance and same n/a rule as syncClockEstErrorMs",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},

	// host-health's labels. Same class and same duty as the block above: each of
	// these is a WORD, host-health is a kind this project owns the runner for,
	// and an unregistered name is assumed thresholdable — so a gate on any of
	// them passed every authoring-time check and then failed closed on every node
	// forever. hostHealthVersion is the sly one here, exactly as computeCap is
	// above: it is "1", so it parses, and a gate on it silently compares a schema
	// version as a decimal.
	"fabricCountersSaturated": {
		Name: "fabricCountersSaturated", Unit: UnitNone,
		FaultCounter: true,
		Description:  "how many IB/RoCE error counters were observed PINNED at their maximum. The IB-spec PMA counters do not wrap — they saturate and stay there until reset — so a port erroring long enough to peg a 16-bit counter shows a delta of ZERO across any window and reads as a clean link. This is the only signal that sees it, and `Equal 0` is the gate",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricSaturatedCounters": {
		Name: "fabricSaturatedCounters", Unit: UnitNone,
		Description:  "comma-separated names of the pegged counters, so a reader knows whether the link is throwing symbol errors or dropping subnet-management packets. A list of labels; gate on fabricCountersSaturated for the count",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricCounterStatus": {
		Name: "fabricCounterStatus", Unit: UnitNone,
		Description:  "whether any IB/RoCE port was visible to the probe at all: ok|absent. `absent` is legitimate — /sys/class/infiniband may be invisible inside the pod depending on the RDMA namespace mode — and it is why every fabric counter is OMITTED rather than zeroed there, so a gate on one fails closed instead of certifying a fabric nobody looked at",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"eccMode": {
		Name: "eccMode", Unit: UnitNone,
		Description:  "the node's ECC mode, as runners report it: \"enabled\", \"disabled\", \"mixed\" (its GPUs disagree) or \"unsupported\" (every GPU answered N/A, so the part has no ECC subsystem; see ECCModeUnsupported). A LABEL: a threshold is compared as a float64, so gating on it fails closed on every node forever and reads as a hardware verdict. It is what tells \"this part has no ECC\" from \"ECC was switched off\", and only the first is declarable as unmeasurable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"eccSource": {
		Name: "eccSource", Unit: UnitNone,
		Description:  "where the ECC counters came from (\"amdgpu-sysfs\"). A LABEL, recorded because eccUncorrectedLifetime means the same thing across vendors only if a reader can see which subsystem produced it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"eccVendorConflict": {
		Name: "eccVendorConflict", Unit: UnitNone,
		Description:  "present only on a node where two vendors' accelerators both have ECC counters to report (\"nvidia+amd\"). One pod gets one image, so this operator does not support such a node; the first reading stands and this records that a second was declined rather than silently overwriting it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdRasUnreadableFiles": {
		Name: "amdRasUnreadableFiles", Unit: UnitNone,
		Description:  "the amdgpu RAS counter files that could not be read, comma-joined. A LABEL, and the reason eccUncorrectedLifetime is absent rather than zero: without it an omitted counter looks identical to one nobody implemented, and the fail-closed verdict has no reason attached",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Classified kernel-log signatures (runners/host-health/kernsig.go). The two
	// counts are windowed like xidEvents, hence Sum. xidFatalEvents is the subset
	// of xidEvents the vendor's catalog classes as hardware damage (double-bit
	// ECC, failed remap, GPU off the bus, GSP failure) and not an application
	// fault, so a profile can tell the two apart.
	"xidFatalEvents": {
		Name: "xidFatalEvents", Unit: UnitNone,
		Description:  "count of Xid errors during the window whose code is classed as hardware damage rather than an application fault (for example 48, 64, 74, 79, 94, 95, 119, 120, 140). A subset of xidEvents. host-health counts every such Xid on the node; the soak family counts, over its own load window, fatal Xid and amdgpu events on the devices it exercised (and any line that names no device)",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// #679. An NVSwitch error names a switch, not a GPU, so a fatal one is in
	// neither xidFatalEvents nor xidFatalOtherDevices; p2p-link-soak and the
	// CUDA soak family, whose loads run over that switch fabric, count it apart
	// and fail on it.
	"sxidFatalEvents": {
		Name: "sxidFatalEvents", Unit: UnitNone,
		Description:  "count of NVSwitch SXid kernel-log lines during the window that the switch driver reports Fatal (pkg/kernsig class sxid_fatal), on any switch. p2p-link-soak and the CUDA soak family (thermal-soak, gpu-burn, power-swing) fail on one: per the Fabric Manager user guide a fatal SXid on an access link surfaces on the GPU as Xid 74/45 and one on a trunk link aborts every CUDA job on the fabric. Absent when the window was not watched cleanly, unless a fatal SXid was read. HGX H100/H200-class NVSwitch systems only: the guide says SXids no longer apply to HGX B200/B300",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"xidFatalOtherDevices": {
		Name: "xidFatalOtherDevices", Unit: UnitNone,
		Description:  "count of fatal Xid or amdgpu kernel-log events during the window on a PCI device this test was NOT exercising. Recorded, never attributed to the test's verdict; the soak family's own fatal count is xidFatalEvents",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdgpuFatalEvents": {
		Name: "amdgpuFatalEvents", Unit: UnitNone,
		Description:  "count of amdgpu kernel-log lines during the window that report an unrecovered or damaging fault: ring timeout, GPU reset or failed reset, RAS poison consumption, uncorrectable RAS errors, bad-page threshold reached, SMU failure",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// host-health's AMD window counters (#317). The page-fault count is
	// pkg/kernsig's Info-class gpu_page_fault line, counted: one fault is an
	// application bug, a storm during a passive window is not, and how many
	// is a storm is the profile's call, so it is Acceptance (gateable) but the
	// runner does not gate it. The fence-ring resets are differenced over the
	// window from debugfs, so they sum.
	"amdgpuPageFaultEvents": {
		Name: "amdgpuPageFaultEvents", Unit: UnitNone,
		Description:  "count of amdgpu VM page-fault kernel-log lines during the window (pkg/kernsig class gpu_page_fault). Not fatal on its own; gate a storm with LessThanOrEqual. Printed whenever the kernel-log scan completed, zero included",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"amdgpuFenceRingResets": {
		Name: "amdgpuFenceRingResets", Unit: UnitNone,
		Description:  "count of amdgpu rings whose debugfs amdgpu_fence_info \"Last reset\" fence value changed during the window, i.e. rings the command processor reset while host-health watched. Needs debugfs mounted and root; omitted, never 0, when it could not be read in both samples",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"amdgpuFenceRings": {
		Name: "amdgpuFenceRings", Unit: UnitNone,
		Description:  "how many amdgpu rings carrying a \"Last reset\" field amdgpuFenceRingResets was computed over. Context, not a count of anything going wrong",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdgpuFenceResetRings": {
		Name: "amdgpuFenceResetRings", Unit: UnitNone,
		Description:  "the rings amdgpuFenceRingResets counted, as \"<dri dir>/<ring>\" comma-joined. A label; absent when none",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"xidUnmeasurableReason": {
		Name: "xidUnmeasurableReason", Unit: UnitNone,
		Description:  "why host-health declared xidEvents, xidFatalEvents and xidPreexisting n/a: the PCI, module and NVML facts that establish the node has no NVIDIA hardware. Free text; never gateable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieLinkUnmeasurableReason": {
		Name: "pcieLinkUnmeasurableReason", Unit: UnitNone,
		Description:  "why host-health declared pcieLinkWidthDeficit and pcieLinkGenDeficit n/a on an NVIDIA node: every GPU reports c2c.mode Enabled and an x1 PCIe link, so it is attached over NVLink-C2C (DGX Spark, GB10) and the nominal link NVML reports is not its host link. Free text; never gateable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdRasUnmeasurableReason": {
		Name: "amdRasUnmeasurableReason", Unit: UnitNone,
		Description:  "why host-health declared the AMD ECC counter n/a: no amdgpu device exposes ras/, and whether a display-class APU was counted as the accelerator. Free text; never gateable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// LABELS: which codes, which classes, which PCI device. Registered Evidence
	// so a gate on one is reported Unsound.
	"xidCodes": {
		Name: "xidCodes", Unit: UnitNone,
		Description:  "every Xid code seen in the window with its count, e.g. \"48x2,79x1\". A label; absent when none were seen",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"sxidCodes": {
		Name: "sxidCodes", Unit: UnitNone,
		Description:  "every NVSwitch error (SXid) logged in the window, by switch PCI address then code and port, e.g. \"0000:05:00.0=20034:link12x1,28002:link5x1\" (pkg/kernsig SXidLine). A label; absent when none were seen. HGX H100/H200-class NVSwitch systems only: the Fabric Manager user guide says SXids no longer apply to HGX B200/B300",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdgpuSignatures": {
		Name: "amdgpuSignatures", Unit: UnitNone,
		Description:  "every recognised amdgpu kernel-log class seen in the window with its count, e.g. \"ring_timeoutx2\". A label; absent when none were seen",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kernelFatalDevices": {
		Name: "kernelFatalDevices", Unit: UnitNone,
		Description:  "per-device attribution of fatal Xid and amdgpu events by PCI address, e.g. \"0000:01:00.0=xid48:ecc_double_bitx1\"; events whose line names no device are under \"unattributed\". A label; absent when none",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"xidSource": {
		Name: "xidSource", Unit: UnitNone,
		Description:  "where the Xid scan read from: agent|kmsg|kernlog|none (agent: the node agent's socket). A label naming the PROVENANCE of xidEvents, and the value that matters most is the one a gate cannot express — \"none\" means the scan did not run, and the counters it would have produced are omitted rather than zeroed, so xidEvents already fails closed on its own",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// A LABEL — free prose naming the path that could not be opened and the
	// remedy — registered under the same duty as pdWedgeSuspected and friends:
	// a first-party metric whose value is words must be registered Evidence, so
	// a gate on it is reported Unsound instead of failing closed on every node
	// in the shape of a hardware verdict. Emitted by host-health and by all
	// four soak-family runners when xid_source=none.
	"xidSourceDetail": {
		Name: "xidSourceDetail", Unit: UnitNone,
		Description:  "why the Xid scan could not run: the path(s) tried and, where the cause is the three-part /dev/kmsg grant, the remedy. Free text for a human; never a number, never gateable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Registered Evidence even though it is an integer, because its emission
	// shape makes any gate on it unsatisfiable-or-vacuous: it is printed only
	// as 1 (a drain lost records — the counters it qualifies are then omitted)
	// and never as 0, so `xidLogDropped Equal 0` would fail every healthy node
	// forever. The linter can only say so if the registry knows the name.
	"xidLogDropped": {
		Name: "xidLogDropped", Unit: UnitNone,
		Description:  "1 when a kernel-log drain lost records (ring wrapped, scan failed, or a read bound was hit); absent otherwise. The counters it qualifies are omitted in the same case, so this is the trace of WHY they are missing — not a counter to gate",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// The coverage self-report for the soak family's window-scoped Xid watch:
	// 1 when a window was watched start to finish, 0 when it was not (no
	// grant, or a drain lost records). BOTH values are positively established
	// facts about the probe — like faultsInjected, this is a self-report and
	// not a hardware measurement, so emitting the 0 breaks no rule.
	//
	// It exists for the SEGMENTED case: foldMetrics keeps a metric if ANY
	// segment reported it, so a 672-segment soak whose segment 300 lost its
	// watch still sums the other segments' honest zeros into an xidEvents a
	// gate would accept — the one segmentation-changes-the-verdict shape the
	// soak rules forbid, reached through a probe rather than a measurement.
	// Sum-aggregated, this key then reads 671, and a profile pairing
	// `xidEvents Equal 0` with `xidWindowsWatched GreaterThanOrEqual <segment
	// count>` certifies only a soak every window of which was observed. On an
	// unsegmented test it is simply 1 or 0, and Equal 1 is the pairing gate.
	"xidWindowsWatched": {
		Name: "xidWindowsWatched", Unit: UnitNone,
		Description:  "how many of this test's execution windows the kernel-log Xid watch covered start to finish: 1 or 0 per window, summed across a segmented soak's segments. Pair a gate on xidEvents with a floor on this to certify only fully-watched soaks",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The cross-segment reference check for the soak family. The reference GEMM
	// is recomputed from deterministic operands in every process, so a healthy
	// part yields the same bit pattern in every segment; within one process the
	// reference can only be compared with itself. The operator carries the last
	// clean segment's digest into the next segment (BURNIN_SOAK_REFERENCE_DIGEST)
	// and the runner reports whether it still matches.
	//
	// A 52-bit value so it is an exact integer in a float64 and a threshold can
	// compare it: `referenceDigest Equal <golden>` is the optional per-model,
	// per-driver golden gate, written in a profile selected for that model.
	"referenceDigest": {
		Name: "referenceDigest", Unit: UnitNone,
		Description:  "order-independent 52-bit digest of the reference GEMM result, combined across the node's devices in device order. Deterministic for a given part, driver and image, so it is comparable across segments and against a golden value; carried by the operator into the next segment. Not a magnitude: gate it only with Equal",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"referenceSeed": {
		Name: "referenceSeed", Unit: UnitNone,
		Description:  "the operand seed this window's reference was computed from (0 is the original operands). The operator varies it per segment and carries a digest only between segments of the SAME seed, so this is what makes referenceDigest comparable; an identifier, with no order a threshold could use",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"referenceChecked": {
		Name: "referenceChecked", Unit: UnitNone,
		Description:  "1 when this window's reference digest was compared with one carried from an earlier segment, absent otherwise; summed across a segmented soak. Pair a gate on referenceDrift with a floor on this (segments minus one) so a soak whose comparisons were lost does not pass",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"referenceDrift": {
		Name: "referenceDrift", Unit: UnitNone,
		Description:  "count of segments whose reference digest differed from the previous clean segment's: the part computed a different answer from the same operands. Absent when nothing was compared, so a gate on it fails closed on a run with no earlier segment",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The same check per device (#763). referenceDigest is one value per node,
	// so a node whose digest moved says only THAT some device computed a
	// different answer. The runner also prints each device's own digest, and
	// the operator compares those per device across segments of the same seed
	// and names the device. Evidence: the gate stays referenceDrift, which
	// already moves when any one device's digest does.
	"referenceDeviceDigests": {
		Name: "referenceDeviceDigests", Unit: UnitNone,
		Description:  "each device's own 52-bit reference digest for this window, as index:digest pairs joined by commas in device order (the same value as reference_digest in that device's per-device.json row). Printed only when every planned device produced one, as referenceDigest is; the operator compares it per device across segments of the same seed (referenceDriftDevices). Identifiers, with no order a threshold could use",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"referenceDriftDevices": {
		Name: "referenceDriftDevices", Unit: UnitNone,
		Description:  "per device, how many segments its own reference digest differed from its digest in the previous clean segment of the same seed, as index:count pairs joined by commas, for every device the operator has compared at least once. Derived by the operator from referenceDeviceDigests; absent until one per-device comparison has run",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"referenceDriftWorstDeviceIndex": {
		Name: "referenceDriftWorstDeviceIndex", Unit: UnitNone,
		Description:  "index of the device whose own reference digest drifted in the most segments (ties go to the lowest index), from referenceDriftDevices. An identifier, with no order a threshold could use; absent while no device has drifted",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Operator-side trends across a segmented soak. A soak that holds clock and
	// throughput for hours and then slides is a part that is degrading, and a floor
	// on the worst window only fires once it has slid far enough. These are
	// derived by internal/controller from each clean segment, never printed by a
	// runner.
	"throughputSlopePctPerHour": {
		Name: "throughputSlopePctPerHour", Unit: UnitNone,
		Description:  "least-squares slope of the per-segment sustained throughput across a segmented soak, as a percentage of its mean per hour of soak (negative is falling). Computed by the operator from sustainedThroughputTflops (or throughputTflops) once at least three segments have reported, and absent before that or when the mean is zero, so a gate fails closed. Fitted per device from each segment's per-device table, and this is the WORST device's slope (its index is the matching …SlopeWorstDeviceIndex); when no per-device table was harvested it is the fit of the node-level, already device-folded, series",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"throughputSlopeWorstDeviceIndex": {
		Name: "throughputSlopeWorstDeviceIndex", Unit: UnitNone,
		Description:  "index of the device whose throughput slope is the worst (lowest for a quantity that should hold, highest for temperature), taken from the per-segment per-device table. An identifier, with no order a threshold could use; absent when the slope came from the node-level fit because no per-device table was harvested",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"throughputSlopeState": {
		Name: "throughputSlopeState", Unit: UnitNone,
		Description:  "the operator's running regression sums behind throughputSlopePctPerHour (per device, idx:n,sumX,sumY,sumXX,sumXY joined by semicolons; -1 is the node-level series), persisted so the slope survives attempt truncation and a controller restart. Bookkeeping, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tempSlopePctPerHour": {
		Name: "tempSlopePctPerHour", Unit: UnitNone,
		Description:  "least-squares slope of the per-segment peak temperature (gpuTempC) across a segmented soak, as a percentage of its mean per hour of soak (negative is falling). Computed by the operator from gpuTempC once at least three segments have reported, and absent before that or when the mean is zero, so a gate fails closed. Fitted per device from each segment's per-device table, and this is the WORST device's slope (its index is the matching …SlopeWorstDeviceIndex); when no per-device table was harvested it is the fit of the node-level, already device-folded, series",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"tempSlopeWorstDeviceIndex": {
		Name: "tempSlopeWorstDeviceIndex", Unit: UnitNone,
		Description:  "index of the device whose temp slope is the worst (lowest for a quantity that should hold, highest for temperature), taken from the per-segment per-device table. An identifier, with no order a threshold could use; absent when the slope came from the node-level fit because no per-device table was harvested",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"tempSlopeState": {
		Name: "tempSlopeState", Unit: UnitNone,
		Description:  "the operator's running regression sums behind tempSlopePctPerHour (per device, idx:n,sumX,sumY,sumXX,sumXY joined by semicolons; -1 is the node-level series), persisted so the slope survives attempt truncation and a controller restart. Bookkeeping, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"clockSlopePctPerHour": {
		Name: "clockSlopePctPerHour", Unit: UnitNone,
		Description:  "least-squares slope of the per-segment sustained clock (sustainedClockPct) across a segmented soak, as a percentage of its mean per hour of soak (negative is falling). Computed by the operator from sustainedClockPct once at least three segments have reported, and absent before that or when the mean is zero, so a gate fails closed. Fitted per device from each segment's per-device table, and this is the WORST device's slope (its index is the matching …SlopeWorstDeviceIndex); when no per-device table was harvested it is the fit of the node-level, already device-folded, series",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"clockSlopeWorstDeviceIndex": {
		Name: "clockSlopeWorstDeviceIndex", Unit: UnitNone,
		Description:  "index of the device whose clock slope is the worst (lowest for a quantity that should hold, highest for temperature), taken from the per-segment per-device table. An identifier, with no order a threshold could use; absent when the slope came from the node-level fit because no per-device table was harvested",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"clockSlopeState": {
		Name: "clockSlopeState", Unit: UnitNone,
		Description:  "the operator's running regression sums behind clockSlopePctPerHour (per device, idx:n,sumX,sumY,sumXX,sumXY joined by semicolons; -1 is the node-level series), persisted so the slope survives attempt truncation and a controller restart. Bookkeeping, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// host-health's count of Xids already in the kernel log when its window
	// OPENED — this boot's earlier history, as distinct from xidEvents' "during
	// the window". Registered now because host-health's own README has always
	// recommended gating it (`xidPreexisting Equal 0`), and writing a threshold
	// is the moment registration is owed.
	"xidPreexisting": {
		Name: "xidPreexisting", Unit: UnitNone,
		Description:  "count of NVIDIA Xid errors already in the kernel log when the scan's window opened — the node's earlier history this boot, not the test's own window. The windowed count is xidEvents",
		Aggregation:  AggLast,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// kernelFatalErrors is the GATEABLE kernel-log count, and it exists because
	// host-health's kernelHwErrors cannot be one: that heuristic keys on the
	// "[Hardware Error]" prefix, which the GHES firmware-first driver prints on
	// every line of CORRECTED records too (measured on a DGX Spark boot log,
	// #538). This one keys on the record's own severity field and on the
	// kernel's uncorrected/fatal wording, so a corrected event never counts.
	// Windowed like xidEvents, hence Sum.
	"kernelFatalErrors": {
		Name: "kernelFatalErrors", Unit: UnitNone,
		FaultCounter: true,
		Description:  "count of kernel log lines whose one class in the signature table (pkg/kernsig) is fatal, during the test window: a fatal Xid or amdgpu class, a GHES record with severity fatal or recoverable, an uncorrected error, an uncorrected machine check, a fatal AER or SXid report, a critical Xid, or a kernel panic. Corrected events are never counted",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"kernelFatalErrorsPreexisting": {
		Name: "kernelFatalErrorsPreexisting", Unit: UnitNone,
		Description:  "count of kernel log lines reporting an uncorrected or fatal hardware event that were already in the log when the scan's window opened — the node's earlier history this boot. The windowed count is kernelFatalErrors",
		Aggregation:  AggLast,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// The per-class kernel-log counters of the host table in pkg/kernsig (the
	// one signature table; GPU classes are xidFatalEvents, amdgpuFatalEvents
	// and their labels), windowed like xidEvents and therefore Sum. Each line
	// has ONE class, so a line feeds at most one of these. Acceptance is
	// reserved for classes whose wording itself states an uncorrected event;
	// the rest are Evidence because their lines are emitted for corrected or
	// informational events as well. A counter is ABSENT, never zero, when the
	// kernel log could not be read (see xidSource).
	"kmsgAerUncorrectedEvents": {
		Name: "kmsgAerUncorrectedEvents", Unit: UnitNone,
		Description:  "count of PCIe AER uncorrected (fatal or non-fatal) error reports in the kernel log during the test window, including the 'PCIe Bus Error: severity=Uncorrected' form",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"kmsgEdacUeEvents": {
		Name: "kmsgEdacUeEvents", Unit: UnitNone,
		Description:  "count of EDAC uncorrectable (UE) memory error lines in the kernel log during the test window",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"kmsgAerCorrectedEvents": {
		Name: "kmsgAerCorrectedEvents", Unit: UnitNone,
		Description:  "count of PCIe AER corrected error reports in the kernel log during the test window. Corrected errors are the link coping, not failing: worth trending, never a verdict on their own",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgEdacCeEvents": {
		Name: "kmsgEdacCeEvents", Unit: UnitNone,
		Description:  "count of EDAC corrected (CE) memory error lines in the kernel log during the test window. Trend it; one is a working part",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgMceEvents": {
		Name: "kmsgMceEvents", Unit: UnitNone,
		Description:  "count of machine check lines in the kernel log during the test window that do not state an uncorrected event (those are kmsgMceUncorrectedEvents). Evidence only: the mcelog 'Machine check events logged' notice is printed for corrected events too",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgSxidEvents": {
		Name: "kmsgSxidEvents", Unit: UnitNone,
		Description:  "count of NVIDIA NVSwitch SXid lines in the kernel log during the test window, of every severity. The fatal ones also count toward kernelFatalErrors",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgNvmeTimeoutEvents": {
		Name: "kmsgNvmeTimeoutEvents", Unit: UnitNone,
		Description:  "count of NVMe I/O timeouts and controller resets in the kernel log during the test window",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgMceUncorrectedEvents": {
		Name: "kmsgMceUncorrectedEvents", Unit: UnitNone,
		Description:  "count of uncorrected or fatal machine check lines in the kernel log during the test window. Also counted in kernelFatalErrors",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"kmsgMlx5HealthEvents": {
		Name: "kmsgMlx5HealthEvents", Unit: UnitNone,
		Description:  "count of mlx5_core firmware-health failure lines (health compromised, fatal error, assert_var, internal firmware error) in the kernel log during the test window",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgSoftLockupEvents": {
		Name: "kmsgSoftLockupEvents", Unit: UnitNone,
		Description:  "count of kernel soft-lockup reports in the log during the test window; a symptom of the load as often as of the part",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgHungTaskEvents": {
		Name: "kmsgHungTaskEvents", Unit: UnitNone,
		Description:  "count of hung-task reports (task blocked for more than N seconds) in the kernel log during the test window",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgRcuStallEvents": {
		Name: "kmsgRcuStallEvents", Unit: UnitNone,
		Description:  "count of RCU stall reports in the kernel log during the test window",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgOomKillEvents": {
		Name: "kmsgOomKillEvents", Unit: UnitNone,
		Description:  "count of OOM-killer kills in the kernel log during the test window. Evidence: a memory test is expected to press on memory, so whether a kill is a fault depends on what was being tested",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgThermalTripEvents": {
		Name: "kmsgThermalTripEvents", Unit: UnitNone,
		Description:  "count of critical-temperature or temperature-above-threshold lines in the kernel log during the test window",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgEventDetail": {
		Name: "kmsgEventDetail", Unit: UnitNone,
		Description:  "the first matched kernel-log events of the window, one line each: severity, sequence number, PCI address and the raw line. Free text for a human; never a number, never gateable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kmsgLastSeq": {
		Name: "kmsgLastSeq", Unit: UnitNone,
		Description:  "the newest /dev/kmsg sequence number this test consumed: where the next segment of a soak resumes so the gap between segments is watched, not skipped",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Host identity from fingerprint-probe (#541). The counts and capacities are
	// Acceptance — a node that should have 20 CPUs and reports 10 has lost a
	// cluster — and the strings are Evidence, like the PCI identity strings.
	"cpuCount": {
		Name: "cpuCount", Unit: UnitNone,
		Description:  "number of CPUs the host's sysfs lists as present",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"performanceCoreCount": {
		Name: "performanceCoreCount", Unit: UnitNone,
		Description:  "number of CPUs in the highest cpu_capacity class (within 90% of the maximum). n/a on a part whose kernel publishes no capacity classes, which means every core is the same",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"memoryTotalGB": {
		Name: "memoryTotalGB", Unit: UnitGigabytes,
		Description:  "total system memory the kernel manages, summed over NUMA nodes, in decimal gigabytes. Below the marketed size by the firmware and kernel reservations, so gate it with a floor measured on a healthy node",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hcaCount": {
		Name: "hcaCount", Unit: UnitNone,
		Description:  "number of RDMA host channel adapters on the PCI bus, by class: InfiniBand controllers (0x0207) from any vendor, plus Ethernet-class (0x0200) devices from a vendor whose adapters present that way in Ethernet mode (Mellanox/NVIDIA 0x15b3). Counted from PCI, so an adapter whose driver never bound is still counted",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"driverBoundDeviceCount": {
		Name: "driverBoundDeviceCount", Unit: UnitNone,
		Description:  "number of PCI devices bound to the vendor accelerator drivers (nvidia, amdgpu), from the driver's own device list. Evidence: NVSwitches also bind the NVIDIA driver, so it can legitimately exceed acceleratorCount",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvmeCount": {
		Name: "nvmeCount", Unit: UnitNone,
		Description:  "number of NVMe controllers in the host's sysfs",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeTotalCapacityGB": {
		Name: "nvmeTotalCapacityGB", Unit: UnitGigabytes,
		Description:  "total capacity of every NVMe namespace, in decimal gigabytes",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeModels": {
		Name: "nvmeModels", Unit: UnitNone,
		Description:  "comma-separated NVMe model strings in controller order. A label; gate on nvmeCount or nvmeTotalCapacityGB instead",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvmePciAddresses": {
		Name: "nvmePciAddresses", Unit: UnitNone,
		Description:  "comma-separated PCI slot addresses of the NVMe controllers, e.g. 0004:01:00.0. A drive in the wrong slot is an assembly fault; compare the string in a report rather than gating on it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Link width, link speed and port state from fingerprint-probe (#718, #724).
	// Same rules as the platform block below: no expectation held by the runner.
	// The per-class link counts FAIL CLOSED: a device whose link cannot be read
	// is counted in pcie<Class>LinksUnknown, which the default gate fails on
	// (GPU, NIC, NVMe; GPU judges width only, Other is reported, not gated),
	// and the degraded count stays a number rather than becoming an n/a a
	// RequiredIfMeasurable gate would skip. Both are omitted when the PCI tree
	// cannot be listed at all.
	"pcieGpuLinksDegraded": {
		Name: "pcieGpuLinksDegraded", Unit: UnitNone,
		Description:  "GPU and accelerator (display 0x03xx and processing-accelerator 0x12xx class) links trained below the WIDTH expected of them: the lower of the device's own max_link_width and the slot's. Width only: a GPU lowers its link speed at idle and the probe reads at idle, so speed is reported in pcieGpuLinkSpeedBelowExpected and gated under load by pcie-link-soak's pcieLinkDowngrades. Gate Equal 0 together with pcieGpuLinksUnknown Equal 0. Always a number when the PCI tree was read: 0 on a node with no GPU. Reads sysfs with no driver; host-health's pcieLinkWidthDeficit is the driver-reported reading and the two are independent",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieGpuLinkSpeedBelowExpected": {
		Name: "pcieGpuLinkSpeedBelowExpected", Unit: UnitNone,
		Description:  "GPU and accelerator links whose current speed is below the lower of the device's and the slot's maximum, read at idle. Evidence, not a gate: a GPU lowers its link speed when idle, so a healthy node reads nonzero. GPU link speed is gated under load by pcie-link-soak (pcieLinkDowngrades). n/a when a GPU's speed could not be read and none is below",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieGpuLinkSpeedDetail": {
		Name: "pcieGpuLinkSpeedDetail", Unit: UnitNone,
		Description:  "the first GPUs counted by pcieGpuLinkSpeedBelowExpected: PCI address, class and current/expected speed in GT/s. A label; omitted when none",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieGpuLinksUnknown": {
		Name: "pcieGpuLinksUnknown", Unit: UnitNone,
		Description:  "GPU and accelerator (display 0x03xx and processing-accelerator 0x12xx class) links that could not be judged: the current or maximum width, or the slot's maximum width, was missing or unreadable (a link reading 0 lanes included); speed figures do not count, since GPU speed is not judged here. Gate Equal 0: an unjudged link FAILS rather than passing as not degraded. Not counted: a virtual function (it shares its physical function's link), a display or other-class function the kernel shows no link files for (conventional PCI), and an integrated endpoint on a root bus whose capability reads zero. pcieLinkUnknownDetail names each",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieGpuLinkSpeedBelowMax": {
		Name: "pcieGpuLinkSpeedBelowMax", Unit: UnitNone,
		Description:  "GPU and accelerator (display 0x03xx and processing-accelerator 0x12xx class) links whose current speed is below the device's own maximum, ignoring the slot. Evidence, not a gate: pcieGpuLinksDegraded is the gate and accounts for the slot. n/a when a device's speed could not be read and none is below",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieNicLinksDegraded": {
		Name: "pcieNicLinksDegraded", Unit: UnitNone,
		Description:  "network controller (0x02xx class) links trained below the width or the speed expected of them. Expected is the lower of the device's own maximum (max_link_width, max_link_speed: LnkCap) and the cap of the port it hangs off (the slot), so a card in a narrower or slower slot is not degraded at the slot's width or speed. Gate Equal 0 together with pcieNicLinksUnknown Equal 0. Always a number when the PCI tree was read: 0 on a node with no device of the class. A link that downshifts its speed at idle to save power reads degraded here; judge such a class under load with pcie-link-soak and drop this gate for it. Reads sysfs with no driver; host-health's pcieLinkWidthDeficit is the driver-reported GPU reading and the two are independent",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieNicLinksUnknown": {
		Name: "pcieNicLinksUnknown", Unit: UnitNone,
		Description:  "network controller (0x02xx class) links that could not be judged: the current or maximum width or speed, or the slot's maximum, was missing or unreadable (a link reading 0 lanes or an unknown speed included). Gate Equal 0: an unjudged link FAILS rather than passing as not degraded. Not counted: a virtual function (it shares its physical function's link), a display or other-class function the kernel shows no link files for (conventional PCI), and an integrated endpoint on a root bus whose capability reads zero. pcieLinkUnknownDetail names each",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieNicLinkSpeedBelowMax": {
		Name: "pcieNicLinkSpeedBelowMax", Unit: UnitNone,
		Description:  "network controller (0x02xx class) links whose current speed is below the device's own maximum, ignoring the slot. Evidence, not a gate: pcieNicLinksDegraded is the gate and accounts for the slot. n/a when a device's speed could not be read and none is below",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieNvmeLinksDegraded": {
		Name: "pcieNvmeLinksDegraded", Unit: UnitNone,
		Description:  "NVMe controller (0x010802 class) links trained below the width or the speed expected of them. Expected is the lower of the device's own maximum (max_link_width, max_link_speed: LnkCap) and the cap of the port it hangs off (the slot), so a card in a narrower or slower slot is not degraded at the slot's width or speed. Gate Equal 0 together with pcieNvmeLinksUnknown Equal 0. Always a number when the PCI tree was read: 0 on a node with no device of the class. A link that downshifts its speed at idle to save power reads degraded here; judge such a class under load with pcie-link-soak and drop this gate for it. Reads sysfs with no driver; host-health's pcieLinkWidthDeficit is the driver-reported GPU reading and the two are independent",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieNvmeLinksUnknown": {
		Name: "pcieNvmeLinksUnknown", Unit: UnitNone,
		Description:  "NVMe controller (0x010802 class) links that could not be judged: the current or maximum width or speed, or the slot's maximum, was missing or unreadable (a link reading 0 lanes or an unknown speed included). Gate Equal 0: an unjudged link FAILS rather than passing as not degraded. Not counted: a virtual function (it shares its physical function's link), a display or other-class function the kernel shows no link files for (conventional PCI), and an integrated endpoint on a root bus whose capability reads zero. pcieLinkUnknownDetail names each",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieNvmeLinkSpeedBelowMax": {
		Name: "pcieNvmeLinkSpeedBelowMax", Unit: UnitNone,
		Description:  "NVMe controller (0x010802 class) links whose current speed is below the device's own maximum, ignoring the slot. Evidence, not a gate: pcieNvmeLinksDegraded is the gate and accounts for the slot. n/a when a device's speed could not be read and none is below",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieOtherLinksDegraded": {
		Name: "pcieOtherLinksDegraded", Unit: UnitNone,
		Description:  "PCIe devices of every other class except bridges and ports (storage HBAs, DPUs and FPGAs that are not network class, USB and SATA controllers) links trained below the width or the speed expected of them. Expected is the lower of the device's own maximum (max_link_width, max_link_speed: LnkCap) and the cap of the port it hangs off (the slot), so a card in a narrower or slower slot is not degraded at the slot's width or speed. NOT gated by default: platform-internal functions report odd link figures on healthy hosts. Gate Equal 0 (opt-in) only after it reads 0 on healthy nodes of the platform. Always a number when the PCI tree was read: 0 on a node with no device of the class. A link that downshifts its speed at idle to save power reads degraded here; judge such a class under load with pcie-link-soak and drop this gate for it. Reads sysfs with no driver; host-health's pcieLinkWidthDeficit is the driver-reported GPU reading and the two are independent",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieOtherLinksUnknown": {
		Name: "pcieOtherLinksUnknown", Unit: UnitNone,
		Description:  "PCIe devices of every other class except bridges and ports (storage HBAs, DPUs and FPGAs that are not network class, USB and SATA controllers) links that could not be judged: the current or maximum width or speed, or the slot's maximum, was missing or unreadable (a link reading 0 lanes or an unknown speed included). NOT gated by default: platform-internal functions can read unknown on healthy hosts. Gate Equal 0 (opt-in) only after it reads 0 on healthy nodes of the platform. Not counted: a virtual function (it shares its physical function's link), a display or other-class function the kernel shows no link files for (conventional PCI), and an integrated endpoint on a root bus whose capability reads zero. pcieLinkUnknownDetail names each",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieOtherLinkSpeedBelowMax": {
		Name: "pcieOtherLinkSpeedBelowMax", Unit: UnitNone,
		Description:  "PCIe devices of every other class except bridges and ports (storage HBAs, DPUs and FPGAs that are not network class, USB and SATA controllers) links whose current speed is below the device's own maximum, ignoring the slot. Evidence, not a gate: pcieOtherLinksDegraded is the gate and accounts for the slot. n/a when a device's speed could not be read and none is below",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieLinksDegraded": {
		Name: "pcieLinksDegraded", Unit: UnitNone,
		Description:  "the sum of pcieGpuLinksDegraded, pcieNicLinksDegraded, pcieNvmeLinksDegraded and pcieOtherLinksDegraded: PCIe links below what device and slot allow (width only for GPUs). Includes the ungated other class; the default gates are per class",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieLinksUnknown": {
		Name: "pcieLinksUnknown", Unit: UnitNone,
		Description:  "the sum of the four per-class pcie<Class>LinksUnknown counts: PCIe links that could not be judged. Gate Equal 0 beside pcieLinksDegraded",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieLinkDetail": {
		Name: "pcieLinkDetail", Unit: UnitNone,
		Description:  "the first degraded PCIe links, one per device: PCI address (BDF), class, current/expected width and current/expected speed in GT/s, e.g. \"0000:3b:00.0 gpu x8/x16 16/32 GT/s\". The runner's log names every one. A label for the human reading a failed pcie<Class>LinksDegraded; omitted when none is degraded",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieLinkUnknownDetail": {
		Name: "pcieLinkUnknownDetail", Unit: UnitNone,
		Description:  "the first PCIe links counted unknown, one per device: PCI address, class and what could not be read. The runner's log names every one. A label; omitted when none",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieUpstreamLinksDegraded": {
		Name: "pcieUpstreamLinksDegraded", Unit: UnitNone,
		Description:  "GPU, network and NVMe devices whose upstream bridge's link is narrower than that bridge's maximum, or narrower than the device's own current width: the bottleneck is behind the device. Devices on a root complex have no upstream port and are not counted. Gate Equal 0. n/a when a bridge's link cannot be read and none is known degraded",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieDevicesAerFatal": {
		Name: "pcieDevicesAerFatal", Unit: UnitNone,
		Description:  "devices among GPUs, network controllers and NVMe with a nonzero fatal AER total (aer_dev_fatal), attributed to the device rather than summed node-wide. Gate Equal 0. n/a when a device exposes no AER counters and none is known faulted",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieDevicesAerNonfatal": {
		Name: "pcieDevicesAerNonfatal", Unit: UnitNone,
		Description:  "devices among GPUs, network controllers and NVMe with a nonzero non-fatal AER total (aer_dev_nonfatal). Gate Equal 0. n/a under the same rule as pcieDevicesAerFatal",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieAerCorrectableTotal": {
		Name: "pcieAerCorrectableTotal", Unit: UnitNone,
		Description:  "sum of the correctable AER totals across GPUs, network controllers and NVMe, since boot. Correctable errors are retried by hardware and a few are normal, so compare with fleet peers rather than gating Equal 0. n/a when any device exposes no AER counters, since a partial sum is not the total",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieLinksBelowExpectedWidth": {
		Name: "pcieLinksBelowExpectedWidth", Unit: UnitNone,
		Description:  "devices whose current link width is below the width the profile expects for their PCI address, set through FINGERPRINT_PROBE_EXPECTED_PCIE_WIDTH in spec.runner.env as comma-separated address-prefix=lanes, longest prefix winning. Emitted only when that variable is set and well formed, so a gate on it without one fails closed. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"pcieUpstreamDetail": {
		Name: "pcieUpstreamDetail", Unit: UnitNone,
		Description:  "the first devices counted by pcieUpstreamLinksDegraded with their bridge and its current and maximum width. A label; omitted when none",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieAerDetail": {
		Name: "pcieAerDetail", Unit: UnitNone,
		Description:  "the first devices with any nonzero AER total, with their correctable, non-fatal and fatal counts. A label naming which card is faulting; omitted when all are clean",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"pcieExpectedWidthDetail": {
		Name: "pcieExpectedWidthDetail", Unit: UnitNone,
		Description:  "the first devices counted by pcieLinksBelowExpectedWidth, with the width they trained at and the width expected. A label; omitted when none",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"ethPortCount": {
		Name: "ethPortCount", Unit: UnitNone,
		Description:  "physical Ethernet interfaces (a backing device, ARPHRD_ETHER): loopback, bridges, veth and bonds are not counted. Management NICs are, so gate it against the platform's own count",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ethPortsDown": {
		Name: "ethPortsDown", Unit: UnitNone,
		Description:  "physical Ethernet interfaces whose operstate is not up. Gate Equal 0 only where every NIC is meant to be connected; management and spare ports are included",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ethPortSpeedMinGbps": {
		Name: "ethPortSpeedMinGbps", Unit: UnitGigabitsPerSecond,
		Description:  "lowest negotiated speed, in Gbps, among Ethernet interfaces that are up (/sys/class/net/*/speed). n/a when none is up or a speed cannot be read. The speed a fabric port should run at is the profile's: gate GreaterThanOrEqual that",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkPortCount": {
		Name: "fabricLinkPortCount", Unit: UnitNone,
		Description:  "InfiniBand ports (link_layer InfiniBand). RoCE ports are Ethernet interfaces and counted in ethPortCount, not here",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkPortsNotActive": {
		Name: "fabricLinkPortsNotActive", Unit: UnitNone,
		Description:  "InfiniBand ports whose logical state is not ACTIVE (INIT, ARMED, DOWN). Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkPortsNotLinkUp": {
		Name: "fabricLinkPortsNotLinkUp", Unit: UnitNone,
		Description:  "InfiniBand ports whose physical state is not LinkUp (Polling, Disabled, LinkErrorRecovery). Gate Equal 0; it separates a dead cable from a link up with no subnet manager, which fabricLinkPortsNotActive alone does not",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkRateMinGbps": {
		Name: "fabricLinkRateMinGbps", Unit: UnitGigabitsPerSecond,
		Description:  "lowest signalling rate, in Gbps, among InfiniBand ports that are ACTIVE (/sys/class/infiniband/*/ports/*/rate). A 400G port that came up at 100G reads 100. n/a when none is active. Gate GreaterThanOrEqual the rate the profile expects",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkWidthMin": {
		Name: "fabricLinkWidthMin", Unit: UnitNone,
		Description:  "narrowest lane count (the 4 of 4X) among ACTIVE InfiniBand ports. n/a when none is active or a rate string does not carry one. Gate GreaterThanOrEqual the width the profile expects",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"portsBelowExpectedSpeed": {
		Name: "portsBelowExpectedSpeed", Unit: UnitNone,
		Description:  "Ethernet and InfiniBand ports that are down or run below the rate in FINGERPRINT_PROBE_EXPECTED_PORT_GBPS, which the profile sets through spec.runner.env; the runner holds no default. Emitted only when that variable is set, so a gate on it without one fails closed. Gate Equal 0. Applies to every counted port, management NICs included",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"portDetail": {
		Name: "portDetail", Unit: UnitNone,
		Description:  "the first ports counted by portsBelowExpectedSpeed, with their rate or down. A label; omitted when none is below",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Host platform conformance from fingerprint-probe (#728, #729). The runner
	// reports what the host says and holds no expectation: the right value for a
	// platform is a profile threshold. Every figure is n/a, never 0, when it could
	// not be read, so a Required gate fails closed. Strings are Evidence.
	"cpuOnlineCount": {
		Name: "cpuOnlineCount", Unit: UnitNone,
		Description:  "number of CPUs the kernel has online (cpu/online). Below cpuCount, which counts present CPUs, means CPUs are offline; n/a when the list cannot be read",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuOfflineCount": {
		Name: "cpuOfflineCount", Unit: UnitNone,
		Description:  "present CPUs minus online CPUs. Gate Equal 0 to refuse a node with a core taken offline by the kernel or firmware",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuSocketCount": {
		Name: "cpuSocketCount", Unit: UnitNone,
		Description:  "distinct physical_package_id values among the CPUs that publish a topology. n/a when none does",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"smtActive": {
		Name: "smtActive", Unit: UnitNone,
		Description:  "1 when simultaneous multithreading is on, 0 when it is off (cpu/smt/active). n/a on a kernel or part that does not report it, which is not the same as off",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuMicrocodeMin": {
		Name: "cpuMicrocodeMin", Unit: UnitNone,
		Description:  "the lowest microcode revision across CPUs, as a decimal integer (the hex form is cpuMicrocode). Gate GreaterThanOrEqual the revision the fleet is meant to run. n/a where /proc/cpuinfo has no microcode line, as on arm64",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuMicrocodeDistinct": {
		Name: "cpuMicrocodeDistinct", Unit: UnitNone,
		Description:  "number of distinct microcode revisions across CPUs; Equal 1 refuses a mixed-stepping or half-updated host",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuGovernorsDistinct": {
		Name: "cpuGovernorsDistinct", Unit: UnitNone,
		Description:  "number of distinct cpufreq scaling governors across CPUs; Equal 1 refuses a host where cores disagree. n/a where cpufreq is not present, as in most VMs",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuPerformanceGovernorCount": {
		Name: "cpuPerformanceGovernorCount", Unit: UnitNone,
		Description:  "CPUs whose cpufreq governor is performance. Gate GreaterThanOrEqual the platform's CPU count to require it; the governor a fleet wants is the profile's decision. n/a without cpufreq",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuBoostEnabled": {
		Name: "cpuBoostEnabled", Unit: UnitNone,
		Description:  "1 when turbo/boost is enabled (cpufreq boost, or the inverse of intel_pstate no_turbo), 0 when disabled. n/a when neither knob exists",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"numaNodeCount": {
		Name: "numaNodeCount", Unit: UnitNone,
		Description:  "NUMA nodes the kernel lists. n/a when the node directory is absent",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"numaNodeCpusMin": {
		Name: "numaNodeCpusMin", Unit: UnitNone,
		Description:  "the fewest CPUs on any NUMA node that has CPUs; memory-only nodes are skipped. A node that lost cores reads lower than its peers. n/a when a cpulist cannot be read",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"acceleratorsNumaUnbound": {
		Name: "acceleratorsNumaUnbound", Unit: UnitNone,
		Description:  "accelerators with no NUMA node (numa_node -1) on a host with more than one node; 0 on a single-node host. n/a when a device's numa_node cannot be read",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"kernelTaintMask": {
		Name: "kernelTaintMask", Unit: UnitNone,
		Description:  "/proc/sys/kernel/tainted as a decimal bitmask. A GPU host is tainted by design (proprietary and out-of-tree modules), so gate Equal the value a healthy node of the fleet shows; kernelTaintFaultBits is the one that is zero on healthy hardware",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"kernelTaintFaultBits": {
		Name: "kernelTaintFaultBits", Unit: UnitNone,
		Description:  "the taint bits that mean misbehaviour since boot: machine check (bit 4), bad page (5), die/oops (7), soft lockup (14). Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hugepagesTotal": {
		Name: "hugepagesTotal", Unit: UnitNone,
		Description:  "HugePages_Total from /proc/meminfo: the pages of the default hugepage size the kernel has reserved",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hugepagesFree": {
		Name: "hugepagesFree", Unit: UnitNone,
		Description:  "HugePages_Free from /proc/meminfo",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hugepagesReservedGB": {
		Name: "hugepagesReservedGB", Unit: UnitGigabytes,
		Description:  "memory reserved as hugepages of the default size, in decimal gigabytes (HugePages_Total times Hugepagesize)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hugepageSizeKiB": {
		Name: "hugepageSizeKiB", Unit: UnitNone,
		Description:  "the default hugepage size in KiB. A nameplate of the kernel's configuration; gate hugepagesTotal or hugepagesReservedGB instead",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuModel": {
		Name: "cpuModel", Unit: UnitNone,
		Description:  "distinct CPU model strings (x86 model name, or arm64 implementer and part IDs), comma-separated. A label; gate cpuCount, cpuSocketCount or cpuMicrocodeMin instead",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuStepping": {
		Name: "cpuStepping", Unit: UnitNone,
		Description:  "distinct CPU stepping values, comma-separated. A label; gate cpuMicrocodeDistinct to refuse a mixed host",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuMicrocode": {
		Name: "cpuMicrocode", Unit: UnitNone,
		Description:  "distinct microcode revisions in hex as /proc/cpuinfo prints them, comma-separated. A label; the gate is cpuMicrocodeMin",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuGovernors": {
		Name: "cpuGovernors", Unit: UnitNone,
		Description:  "distinct cpufreq governors, comma-separated. A label; gate cpuGovernorsDistinct or cpuPerformanceGovernorCount",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kernelTaintFlags": {
		Name: "kernelTaintFlags", Unit: UnitNone,
		Description:  "the set taint flags as the kernel's letters (P proprietary module, M machine check, ...), or none. A label; gate kernelTaintMask or kernelTaintFaultBits",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"transparentHugepages": {
		Name: "transparentHugepages", Unit: UnitNone,
		Description:  "the selected transparent hugepage mode: always, madvise or never. A label; compare it in a report",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"dimmCount": {
		Name: "dimmCount", Unit: UnitNone,
		Description:  "memory modules installed, from SMBIOS type 17 records whose size is not 0. A missing module otherwise shows only as a lower memoryTotalGB. n/a when the table is unreadable (it is root-only), malformed, or any slot's size is unknown",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"dimmSlotCount": {
		Name: "dimmSlotCount", Unit: UnitNone,
		Description:  "memory sockets the firmware describes, populated or not; the platform's slot count, for context against dimmCount",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"dimmsBelowRatedSpeed": {
		Name: "dimmsBelowRatedSpeed", Unit: UnitNone,
		Description:  "populated modules whose configured speed is below their rated speed: a module that trained slow, or a channel running below spec. n/a when any module's speed is unknown",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"dimmTotalGB": {
		Name: "dimmTotalGB", Unit: UnitGigabytes,
		Description:  "summed size of installed modules from SMBIOS, in decimal gigabytes: the nameplate to compare with memoryTotalGB, which the kernel and firmware reserve from",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"dimmSizesMB": {
		Name: "dimmSizesMB", Unit: UnitNone,
		Description:  "distinct module sizes in MB, comma-separated. A label; a mixed set shows in a report",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"dimmManufacturers": {
		Name: "dimmManufacturers", Unit: UnitNone,
		Description:  "distinct module manufacturers as SMBIOS reports them, comma-separated. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"dimmPartNumbers": {
		Name: "dimmPartNumbers", Unit: UnitNone,
		Description:  "distinct module part numbers, comma-separated. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"dimmConfiguredSpeeds": {
		Name: "dimmConfiguredSpeeds", Unit: UnitNone,
		Description:  "distinct configured module speeds in MT/s, comma-separated. A label; gate dimmsBelowRatedSpeed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"dimmSerialDigests": {
		Name: "dimmSerialDigests", Unit: UnitNone,
		Description:  "the first 16 hex of SHA-256 over each module's serial, in table order. The serial itself is never emitted; two nodes sharing a digest are one module seen twice. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"clockSynchronized": {
		Name: "clockSynchronized", Unit: UnitNone,
		Description:  "1 when the kernel reports the clock as synchronised (adjtimex state is not TIME_ERROR and STA_UNSYNC is clear), 0 when not. n/a where adjtimex is unavailable (non-Linux). Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"clockOffsetAbsUs": {
		Name: "clockOffsetAbsUs", Unit: UnitMicroseconds,
		Description:  "absolute clock offset from the kernel's discipline source, in microseconds (adjtimex offset, nanoseconds converted when STA_NANO is set). Meaningful only while clockSynchronized is 1; n/a where adjtimex is unavailable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cmdlineMitigationsOff": {
		Name: "cmdlineMitigationsOff", Unit: UnitNone,
		Description:  "1 when /proc/cmdline contains mitigations=off, 0 when not; n/a when the command line cannot be read",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cmdlineIsolcpus": {
		Name: "cmdlineIsolcpus", Unit: UnitNone,
		Description:  "1 when /proc/cmdline sets isolcpus, 0 when not; n/a when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cmdlineHugepagesSet": {
		Name: "cmdlineHugepagesSet", Unit: UnitNone,
		Description:  "1 when /proc/cmdline sets hugepages or hugepagesz, 0 when not; n/a when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cmdlineIommuOn": {
		Name: "cmdlineIommuOn", Unit: UnitNone,
		Description:  "1 when /proc/cmdline enables the IOMMU (intel_iommu=on, amd_iommu=on, iommu=pt or iommu.passthrough=1), 0 when not; n/a when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cmdline": {
		Name: "cmdline", Unit: UnitNone,
		Description:  "the kernel command line, whitespace-normalised. A label that may carry site-specific values; gate the cmdline* booleans, or compare cmdlineDigest across nodes in a report",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cmdlineDigest": {
		Name: "cmdlineDigest", Unit: UnitNone,
		Description:  "the first 16 hex of SHA-256 over the normalised kernel command line; equal digests mean equal command lines. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Firmware inventory from fingerprint-probe (#681, #709, #654) and the
	// conformance pkg/verdict.ApplyManifest derives from it. The versions are
	// labels; the manifest, not the runner, holds what is acceptable.
	"biosVersion": {
		Name: "biosVersion", Unit: UnitNone,
		Description:  "SMBIOS BIOS/UEFI version (/sys/class/dmi/id/bios_version). A label: gate biosVersionConformant through a manifest. n/a when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"biosVendor": {
		Name: "biosVendor", Unit: UnitNone,
		Description:  "SMBIOS BIOS vendor. A label; omitted when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"biosDate": {
		Name: "biosDate", Unit: UnitNone,
		Description:  "SMBIOS BIOS release date, as the firmware writes it. A label; omitted when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"systemVendor": {
		Name: "systemVendor", Unit: UnitNone,
		Description:  "SMBIOS system manufacturer (sys_vendor). A label; omitted when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"systemProductName": {
		Name: "systemProductName", Unit: UnitNone,
		Description:  "SMBIOS system product name. A label; omitted when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"boardVendor": {
		Name: "boardVendor", Unit: UnitNone,
		Description:  "SMBIOS baseboard manufacturer. A label; omitted when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"boardName": {
		Name: "boardName", Unit: UnitNone,
		Description:  "SMBIOS baseboard product name. A label; omitted when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"systemSerialDigest": {
		Name: "systemSerialDigest", Unit: UnitNone,
		Description:  "the first 16 hex of SHA-256 over the SMBIOS system serial (root-only to read); never the serial itself. Omitted when unreadable or an unprogrammed placeholder. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"boardSerialDigest": {
		Name: "boardSerialDigest", Unit: UnitNone,
		Description:  "the first 16 hex of SHA-256 over the SMBIOS baseboard serial (root-only to read); never the serial itself. Omitted when unreadable or an unprogrammed placeholder. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"bmcFirmwareVersion": {
		Name: "bmcFirmwareVersion", Unit: UnitNone,
		Description:  "BMC firmware revision from the IPMI driver's ipmi_bmc platform device (with its aux revision when published). n/a when no IPMI driver is bound, which cannot be told apart from no BMC. A label: gate bmcFirmwareVersionConformant through a manifest",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuVbiosVersions": {
		Name: "gpuVbiosVersions", Unit: UnitNone,
		Description:  "distinct GPU VBIOS versions on the node, sorted, comma-joined: NVIDIA from nvidia-smi -q -x when present, else /proc/driver/nvidia; AMD from sysfs vbios_version. n/a on a node with no accelerator or when any accelerator's VBIOS is unreadable. A label: gate gpuVbiosVersionsConformant through a manifest, or gpuVbiosMixed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuSerialDigests": {
		Name: "gpuSerialDigests", Unit: UnitNone,
		Description:  "the first 16 hex of SHA-256 over each GPU serial (AMD sysfs serial_number; NVIDIA from nvidia-smi -q -x when present), in slot order; never the serial itself. Omitted when none is readable. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nicFirmwareVersions": {
		Name: "nicFirmwareVersions", Unit: UnitNone,
		Description:  "distinct firmware versions of the node's NICs, sorted, comma-joined: every physical Ethernet interface and every RDMA device, one per PCI function, from class/infiniband fw_ver where the function has one and the ETHTOOL_GDRVINFO ioctl otherwise (which reaches an interface only from the host network namespace: set spec.runner.hostNetwork). n/a with no NIC or any NIC unreadable. A label: gate nicFirmwareVersionsConformant through a manifest",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"manifestDetail": {
		Name: "manifestDetail", Unit: UnitNone,
		Description:  "the manifest components outside their allowed set and the values they reported. A label for the human reading a failed manifestNonConformant; omitted when everything conforms",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuInforomVersions": {
		Name: "gpuInforomVersions", Unit: UnitNone,
		Description:  "distinct NVIDIA InfoROM image versions on the node, sorted, comma-joined, from nvidia-smi -q -x when the pod has nvidia-smi (the container toolkit injects it with NVIDIA_DRIVER_CAPABILITIES including utility). n/a when nvidia-smi is absent, when any NVIDIA GPU's image version is unreadable, and on a node with no NVIDIA GPU. A label: gate gpuInforomVersionsConformant through a manifest, or gpuInforomMixed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuBoardPartNumbers": {
		Name: "gpuBoardPartNumbers", Unit: UnitNone,
		Description:  "distinct NVIDIA board part numbers on the node, from nvidia-smi -q -x. A label; omitted when unavailable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"gpuUuidDigests": {
		Name: "gpuUuidDigests", Unit: UnitNone,
		Description:  "the first 16 hex of SHA-256 over each GPU's own identity (NVIDIA UUID from nvidia-smi -q -x, AMD unique_id from sysfs), in slot order; never the identity itself. A swapped card changes it with no model or firmware moving. NodeFingerprint keeps it as inventory. A label; omitted when none is readable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"uefiBoot": {
		Name: "uefiBoot", Unit: UnitNone,
		Description:  "1 when the kernel was booted by UEFI (/sys/firmware/efi exists), 0 for a legacy (CSM) boot. n/a when /sys/firmware is not readable. A BIOS setting of record",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"secureBootEnabled": {
		Name: "secureBootEnabled", Unit: UnitNone,
		Description:  "the UEFI SecureBoot variable (efivarfs, read-only): 1 enforcing, 0 not. n/a on a legacy boot or when the variable is unreadable. Gate Equal 1 where the fleet requires it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"secureBootSetupMode": {
		Name: "secureBootSetupMode", Unit: UnitNone,
		Description:  "the UEFI SetupMode variable: 1 when no platform key is enrolled (Secure Boot cannot be enforced), 0 otherwise. n/a on a legacy boot or when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"iommuEnabled": {
		Name: "iommuEnabled", Unit: UnitNone,
		Description:  "1 when an IOMMU (VT-d, AMD-Vi, SMMU) is registered under /sys/class/iommu, 0 when the class is present and empty (left off by firmware or the command line). n/a when the class does not exist",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"biosSettingsNotReadable": {
		Name: "biosSettingsNotReadable", Unit: UnitNone,
		Description:  "why the BIOS settings beyond uefiBoot, secureBootEnabled and iommuEnabled are not in the inventory: they are not exposed read-only in a vendor-neutral form and need a vendor tool or Redfish. A constant label, emitted so the absence is stated rather than silent",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"inventoryChangedComponents": {
		Name: "inventoryChangedComponents", Unit: UnitNone,
		Description:       "derived by the operator, not a runner: how many firmware, BIOS-setting or device-identity components of this fingerprint-probe result differ from the node's NodeFingerprint inventory (the previous probe result), both values known. Gate Equal 0 to refuse firmware that changed between runs. n/a when the fingerprint holds no inventory yet; absent when the fingerprint cannot be read, so a gate fails closed",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"inventoryChangeDetail": {
		Name: "inventoryChangeDetail", Unit: UnitNone,
		Description:  "derived by the operator: which inventory components changed since the previous probe result, from what to what. Emitted only when inventoryChangedComponents is above 0. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fingerprintDrifted": {
		Name: "fingerprintDrifted", Unit: UnitNone,
		Description:  "derived by the operator: 1 when the node's NodeFingerprint has Drifted=True (labels, digest or firmware inventory changed since its baseline; sticky until the fingerprint is deleted to re-baseline), 0 otherwise. Absent when the fingerprint cannot be read",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cudaVersion": {
		Name: "cudaVersion", Unit: UnitNone,
		Description:  "the CUDA version the installed driver supports, from nvidia-smi -q -x. A major.minor label that would compare as a decimal; omitted when unavailable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Host software versions (#955), fingerprint-probe: labels a manifest
	// component gates through <metric>Conformant.
	"kernelRelease": {
		Name: "kernelRelease", Unit: UnitNone,
		Description:  "the running kernel's release string (/proc/sys/kernel/osrelease, as uname -r prints it). A label: gate kernelReleaseConformant through a manifest. n/a when unreadable",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdgpuDriverVersion": {
		Name: "amdgpuDriverVersion", Unit: UnitNone,
		Description:  "the amdgpu kernel driver's module version (/sys/module/amdgpu/version, which amd-smi and rocminfo read; set by AMD's out-of-tree driver). A label. n/a for the in-tree driver, which has none; omitted when amdgpu is not loaded",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"rocmVersion": {
		Name: "rocmVersion", Unit: UnitNone,
		Description:  "the host's ROCm release (<ROCm root>/.info/version from rocm-core), read only from the mount FINGERPRINT_PROBE_ROCM_ROOT names. A label. n/a when unset or unreadable; omitted on a node with no AMD accelerator or amdgpu module",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"kernelReleaseConformant": {
		Name: "kernelReleaseConformant", Unit: UnitNone,
		Description:  "1 when kernelRelease is in the manifest's allowed set, 0 when not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"amdgpuDriverVersionConformant": {
		Name: "amdgpuDriverVersionConformant", Unit: UnitNone,
		Description:  "1 when amdgpuDriverVersion is in the manifest's allowed set, 0 when not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"rocmVersionConformant": {
		Name: "rocmVersionConformant", Unit: UnitNone,
		Description:  "1 when rocmVersion is in the manifest's allowed set, 0 when not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gpuInforomMixed": {
		Name: "gpuInforomMixed", Unit: UnitNone,
		Description:  "NVIDIA GPU models on the node running more than one InfoROM image version. n/a when gpuInforomVersions is. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gpuInforomVersionsConformant": {
		Name: "gpuInforomVersionsConformant", Unit: UnitNone,
		Description:  "1 when every gpuInforomVersions element is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gpuVbiosMixed": {
		Name: "gpuVbiosMixed", Unit: UnitNone,
		Description:  "GPU models on the node running more than one VBIOS version (models are compared with themselves only). n/a when any VBIOS is unreadable. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicFirmwareMixed": {
		Name: "nicFirmwareMixed", Unit: UnitNone,
		Description:  "NIC models (RDMA hca_type, or kernel driver and PCI device ID) on the node running more than one firmware version. n/a when nicFirmwareVersions is. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeFirmwareMixed": {
		Name: "nvmeFirmwareMixed", Unit: UnitNone,
		Description:  "NVMe models on the node running more than one firmware revision. n/a when nvmeFirmwareRevisions is. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"manifestNonConformant": {
		Name: "manifestNonConformant", Unit: UnitNone,
		Description:  "manifest components whose reported value is outside the declared allowed set, derived at verdict time by pkg/verdict.ApplyManifest. Absent if any component's metric was not reported, n/a if any was n/a. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"biosVersionConformant": {
		Name: "biosVersionConformant", Unit: UnitNone,
		Description:  "1 when biosVersion is in the manifest's allowed set, 0 when not; derived by pkg/verdict.ApplyManifest, absent without a manifest component for it. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"bmcFirmwareVersionConformant": {
		Name: "bmcFirmwareVersionConformant", Unit: UnitNone,
		Description:  "1 when bmcFirmwareVersion is in the manifest's allowed set, 0 when not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"gpuVbiosVersionsConformant": {
		Name: "gpuVbiosVersionsConformant", Unit: UnitNone,
		Description:  "1 when every gpuVbiosVersions element is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nicFirmwareVersionsConformant": {
		Name: "nicFirmwareVersionsConformant", Unit: UnitNone,
		Description:  "1 when every nicFirmwareVersions element is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeFirmwareRevisionsConformant": {
		Name: "nvmeFirmwareRevisionsConformant", Unit: UnitNone,
		Description:  "1 when every drive's revision in nvmeFirmwareRevisions is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// cpu-soak (#760). A sustained, CHECKED load rather than a benchmark: the
	// floor is the worst window relative to the best, so a part that throttles
	// once hot reads low however fast it started.
	"cpuSoakThroughputFloorPct": {
		Name: "cpuSoakThroughputFloorPct", Unit: UnitPercent,
		Description:  "the worst measurement window's completed kernel iterations across every worker, as a percentage of the best window's: 100 is a CPU that held its throughput for the whole soak, and a part that throttles or loses a core once hot reads lower",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuSoakWorkers": {
		Name: "cpuSoakWorkers", Unit: UnitNone,
		Description:  "how many worker threads the soak ran: one per CPU in the pod's affinity mask",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuSoakWindows": {
		Name: "cpuSoakWindows", Unit: UnitNone,
		Description:  "how many complete measurement windows the soak timed; the throughput floor is taken over these",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// disk-soak (#760). Floors are the worst COMPLETE pass in each direction;
	// a pass cut short by the deadline is not timed.
	"diskSoakWriteFloorMBs": {
		Name: "diskSoakWriteFloorMBs", Unit: UnitMegabytesPerSecond,
		Description:  "the slowest complete sequential write pass of a disk soak, decimal MB/s with fsync inside the window and the page cache bypassed",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"diskSoakReadFloorMBs": {
		Name: "diskSoakReadFloorMBs", Unit: UnitMegabytesPerSecond,
		Description:  "the slowest complete sequential read-back pass of a disk soak, decimal MB/s, page cache bypassed",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"diskSoakVerifyErrors": {
		Name: "diskSoakVerifyErrors", Unit: UnitNone,
		Description:  "count of blocks a disk soak read back that did not hold what that pass wrote — silent corruption from a device that reported success. A zero here IS a measurement",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"diskSoakPasses": {
		Name: "diskSoakPasses", Unit: UnitNone,
		Description:  "how many complete write-and-verify passes a disk soak finished",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},

	// hpl-mxp (#684). Rank 0 alone reports the solve — it is one collective
	// answer about the whole grid — so every solve metric is Collective across
	// ranks. Across the windows of a segmented soak the throughput floor takes
	// Min and the residual takes Max: the worst solve describes the rack.
	// Per-node power and temperature reuse powerDrawW, gpuTempC and
	// meanTempUnderLoadC, which already combine Max across ranks, so a group
	// result keeps the hottest tray and its readings name the rank.
	"hplMxpGflops": {
		Name: "hplMxpGflops", Unit: UnitGigaflops,
		Description:  "the SLOWEST HPL-MxP solve in the window, in GFLOP/s as the benchmark itself scores it (2/3·N³ + 3/2·N² over wall time, iterative refinement included), for the whole grid of ranks. One number about the collective, so it is only comparable across runs with the same node count, N and grid",
		Aggregation:  AggMin,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hplMxpPeakGflops": {
		Name: "hplMxpPeakGflops", Unit: UnitGigaflops,
		Description:  "the FASTEST solve in the window, published so the spread to hplMxpGflops can be read; as the best solve it is the figure a part that degrades under sustained load still satisfies, which is why it is evidence and not the gate",
		Aggregation:  AggMax,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hplMxpScaledResidual": {
		Name: "hplMxpScaledResidual", Unit: UnitNone,
		Description:  "the LARGEST scaled residual ||Ax-b||_oo/(eps·(||A||_oo·||x||_oo+||b||_oo)·N) of any solve in the window. The benchmark's own correctness check compares it against hplMxpResidualThreshold and the runner already exits 1 on a failure, so a gate here is only useful as a tighter bound than the benchmark's",
		Aggregation:  AggMax,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hplMxpResidualThreshold": {
		Name: "hplMxpResidualThreshold", Unit: UnitNone,
		Description:  "the threshold the benchmark compared each scaled residual against (16.0 in the reference input); a configured input echoed back so the residual verdict can be audited, not a reading",
		Aggregation:  AggLast,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hplMxpResidualFailures": {
		Name: "hplMxpResidualFailures", Unit: UnitNone,
		Description:  "how many solves in the window the benchmark's own residual check FAILED. Any failure already exits 1, so this counts how often a faulty collective produced a wrong answer, not whether it did",
		Aggregation:  AggSum,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hplMxpSolves": {
		Name: "hplMxpSolves", Unit: UnitNone,
		Description:  "how many complete solves the window held; how much evidence the throughput and residual figures rest on, a property of N and the duration budget rather than of the hardware",
		Aggregation:  AggSum,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hplMxpRefinementSteps": {
		Name: "hplMxpRefinementSteps", Unit: UnitNone,
		Description:  "the MOST iterative-refinement corrections any solve in the window needed to reach its residual (the NVIDIA runner's in-house solver; rocHPL-MxP does not report it). A healthy part converges in a handful; a count that climbs between runs on the same N is low-precision arithmetic going wrong before it is wrong enough to fail the residual check. Evidence, with no calibrated ceiling",
		Aggregation:  AggMax,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hplMxpMatrixN": {
		Name: "hplMxpMatrixN", Unit: UnitNone,
		Description:  "the global matrix order N the solves ran at; an input, and the reason two runs' GFLOP/s are or are not comparable",
		Aggregation:  AggLast,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hplMxpGridRanks": {
		Name: "hplMxpGridRanks", Unit: UnitNone,
		Description:  "P·Q, the number of MPI ranks (one per accelerator) the solve was distributed over; an input, echoed so a result says how big the collective was",
		Aggregation:  AggLast,
		Combination:  CombineCollective,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fmaAvx512SingleCoreGflops": {
		Name: "fmaAvx512SingleCoreGflops", Unit: UnitGigaflops,
		Description:  "double FMA over 512-bit vectors on ONE core, same chains as fmaSingleCoreGflops; reported only where cpuid reports AVX-512F, so absent (not n/a) on parts without it",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fmaAvx512AllCoreGflops": {
		Name: "fmaAvx512AllCoreGflops", Unit: UnitGigaflops,
		Description:  "the AVX-512 kernel on every allowed core at once; absent on parts without AVX-512F",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuBenchIsa": {
		Name: "cpuBenchIsa", Unit: UnitNone,
		Description:  "the widest vector ISA cpu-bench ran: avx512, avx2 or baseline (non-x86). A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"numaNodes": {
		Name: "numaNodes", Unit: UnitNone,
		Description:  "NUMA nodes with at least one CPU the pod may use; the per-node figures exist only when this is 2 or more",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fmaNodeMinGflops": {
		Name: "fmaNodeMinGflops", Unit: UnitGigaflops,
		Description:       "lowest per-NUMA-node all-core FMA figure; one worker set pinned to each node in turn. n/a on a single-node part",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"fmaNodeMaxGflops": {
		Name: "fmaNodeMaxGflops", Unit: UnitGigaflops,
		Description:       "highest per-NUMA-node all-core FMA figure; n/a on a single-node part",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseEvidence,
		MayBeUnmeasurable: true,
	},
	"fmaNodeSpreadPct": {
		Name: "fmaNodeSpreadPct", Unit: UnitPercent,
		Description:       "how far the slowest NUMA node trails the fastest in all-core FMA, (max-min)/max; a node with a degraded core or a clock limit shows here. n/a on a single-node part, so gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"hostStreamTriadNodeMinGBs": {
		Name: "hostStreamTriadNodeMinGBs", Unit: UnitGigabytesPerSecond,
		Description:       "lowest per-NUMA-node STREAM triad, each node running its own pinned threads on first-touch local memory. n/a on a single-node part",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"hostStreamTriadNodeMaxGBs": {
		Name: "hostStreamTriadNodeMaxGBs", Unit: UnitGigabytesPerSecond,
		Description:       "highest per-NUMA-node STREAM triad; n/a on a single-node part",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseEvidence,
		MayBeUnmeasurable: true,
	},
	"hostStreamTriadNodeSpreadPct": {
		Name: "hostStreamTriadNodeSpreadPct", Unit: UnitPercent,
		Description:       "how far the slowest NUMA node trails the fastest in local STREAM triad; a node with an unpopulated or degraded memory channel shows here. n/a on a single-node part, so gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuPackagePowerW": {
		Name: "cpuPackagePowerW", Unit: UnitWatts,
		Description:  "average CPU package power over the whole run: energy counter delta (powercap RAPL package zones, or amd_energy sockets) divided by wall time; where those are unreadable, the mean of once-a-second ACPI power meter readings labelled \"Grace Power Socket\" (NVIDIA Grace, which includes the chip's LPDDR). cpuPackagePowerSource says which. n/a only where neither EXISTS (an x86 host has no Grace meter); omitted, never 0, where one exists and could not be read for the whole run, which is the default for an unprivileged pod on x86 (energy_uj is root-only)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuPackagePowerSource": {
		Name: "cpuPackagePowerSource", Unit: UnitNone,
		Description:  "where cpuPackagePowerW came from: energy_counter, acpi_power_meter or none. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuPackageTempPeakC": {
		Name: "cpuPackageTempPeakC", Unit: UnitCelsius,
		Description:  "hottest CPU temperature sampled once a second during the run, from hwmon devices named k10temp or coretemp, or on arm64 where there is neither from ACPI thermal zones of type acpitz (NVIDIA Grace; never looked for on x86). cpuTempSource says which. n/a only where no such sensor exists; omitted where one exists and some sample could not read it, as a peak over the readable rest could be lower than the truth",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuTempSource": {
		Name: "cpuTempSource", Unit: UnitNone,
		Description:  "where cpuPackageTempPeakC came from: hwmon (k10temp or coretemp), acpitz or none. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// The host CPU under load (#951): throttle counters, the clock the loaded
	// cores held, and machine checks, all over cpu-bench's own run. n/a is a
	// platform without the interface; a present but unreadable one is omitted.
	"cpuThrottleEventsDelta": {
		Name: "cpuThrottleEventsDelta", Unit: UnitNone,
		Description:       "thermal-throttle events during the run: cpuCoreThrottleEventsDelta plus cpuPackageThrottleEventsDelta. A part that clocks down under all-core load shows here even when no throughput floor is gated. n/a where no CPU has thermal_throttle (AMD, Arm); omitted when some CPU's counters are unreadable. Gate Equal 0, RequiredIfMeasurable",
		Aggregation:       AggSum,
		Combination:       CombineSum,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuCoreThrottleEventsDelta": {
		Name: "cpuCoreThrottleEventsDelta", Unit: UnitNone,
		Description:       "core_throttle_count added during the run, summed over the pod's CPUs (/sys/devices/system/cpu/cpu*/thermal_throttle). n/a and omitted as cpuThrottleEventsDelta",
		Aggregation:       AggSum,
		Combination:       CombineSum,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuPackageThrottleEventsDelta": {
		Name: "cpuPackageThrottleEventsDelta", Unit: UnitNone,
		Description:       "package_throttle_count added during the run, read once per socket the pod's CPUs are on. n/a and omitted as cpuThrottleEventsDelta",
		Aggregation:       AggSum,
		Combination:       CombineSum,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuFreqMinMHz": {
		Name: "cpuFreqMinMHz", Unit: UnitMegahertz,
		Description:       "lowest scaling_cur_freq of any loaded core in any once-a-second sample during the all-core FMA phases (the AVX-512 phase excluded, as it lowers the clock by design). n/a where no CPU has cpufreq; omitted when some loaded CPU's is unreadable",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuFreqMedianMHz": {
		Name: "cpuFreqMedianMHz", Unit: UnitMegahertz,
		Description:       "the clock the loaded cores held during the all-core FMA phases: per socket, the median over samples of each sample's median core; the lowest socket. n/a and omitted as cpuFreqMinMHz",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuFreqMedianOfMaxPct": {
		Name: "cpuFreqMedianOfMaxPct", Unit: UnitPercent,
		Description:       "each socket's cpuFreqMedianMHz as a percentage of its cpuinfo_max_freq (the hardware ceiling, single-core turbo where the driver reports it, so a healthy all-core figure sits below 100); the lowest socket. n/a and omitted as cpuFreqMinMHz, and omitted where cpuinfo_max_freq is unreadable",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuFreqSamples": {
		Name: "cpuFreqSamples", Unit: UnitNone,
		Description:  "how many once-a-second frequency samples the cpuFreq* figures are built from",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuMceCorrected": {
		Name: "cpuMceCorrected", Unit: UnitNone,
		Description:  "kernel log lines reporting a CORRECTED hardware error during the run (x86 machine-check bank records and \"events logged\", GHES corrected, EDAC CE), classified by pkg/kernsig. Lines, not events: one error can print more than one. Omitted (never 0) without a readable /dev/kmsg, without the platform's error-reporting path, or when records were dropped. Gate with a ceiling",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuMceUncorrected": {
		Name: "cpuMceUncorrected", Unit: UnitNone,
		Description:  "kernel log lines reporting an UNCORRECTED hardware error during the run (x86 machine-check exceptions and bank records with UC set, GHES recoverable or fatal, EDAC UE, memory_failure), classified by pkg/kernsig. The runner exits CPU_BENCH_FAIL on any. Omitted as cpuMceCorrected. Gate Equal 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuMceCorrectedPerHour": {
		Name: "cpuMceCorrectedPerHour", Unit: UnitNone,
		Description:  "cpuMceCorrected scaled to an hour of the run's wall time: the corrected-rate ceiling, comparable across run lengths. Lines, not events, as cpuMceCorrected (one x86 event can print two). Omitted as cpuMceCorrected, and for a run under one second",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpuMceUnattributed": {
		Name: "cpuMceUnattributed", Unit: UnitNone,
		Description:  "machine-check lines (corrected and uncorrected) counted in cpuMceCorrected or cpuMceUncorrected that no socket could be named for: every line but an x86 bank record (events logged, GHES, EDAC, memory_failure), and a bank record whose CPU has no readable physical_package_id. The attributed rest is printed per socket as cpuMceSocket<N>Corrected and cpuMceSocket<N>Uncorrected. Omitted as cpuMceCorrected",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuMceSource": {
		Name: "cpuMceSource", Unit: UnitNone,
		Description:  "kmsg when cpuMceCorrected and cpuMceUncorrected were counted, none when they are omitted (stderr says why). A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// PHY error deltas and LLDP cabling from fingerprint-probe (#725, #727). Same
	// rules as the blocks around it: no topology held by the runner, n/a and never
	// 0 when unreadable.
	"ethRxCrcErrorsDelta": {
		Name: "ethRxCrcErrorsDelta", Unit: UnitNone,
		Description:  "frame CRC errors received on physical Ethernet interfaces between the runner's two reads of rx_crc_errors, summed over the ports. A marginal optic or cable shows here before it shows in bandwidth. Over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS in spec.runner.env; n/a with no window, when any port lacks the counter, or when a counter went backwards (a driver reload), never 0. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ethRxErrorsDelta": {
		Name: "ethRxErrorsDelta", Unit: UnitNone,
		Description:  "rx_errors added on physical Ethernet interfaces over the window, summed. Over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS in spec.runner.env; n/a with no window, when any port lacks the counter, or when a counter went backwards (a driver reload), never 0. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ethTxErrorsDelta": {
		Name: "ethTxErrorsDelta", Unit: UnitNone,
		Description:  "tx_errors added on physical Ethernet interfaces over the window, summed. Over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS in spec.runner.env; n/a with no window, when any port lacks the counter, or when a counter went backwards (a driver reload), never 0. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkSymbolErrorsDelta": {
		Name: "fabricLinkSymbolErrorsDelta", Unit: UnitNone,
		Description:  "InfiniBand symbol_error added over the window, summed over ports: the signal-integrity counter of the link. Over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS in spec.runner.env; n/a with no window, when any port lacks the counter, or when a counter went backwards (a driver reload), never 0. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkErrorRecoveryDelta": {
		Name: "fabricLinkErrorRecoveryDelta", Unit: UnitNone,
		Description:  "InfiniBand link_error_recovery added over the window: the link retrained after errors. Over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS in spec.runner.env; n/a with no window, when any port lacks the counter, or when a counter went backwards (a driver reload), never 0. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkDownedDelta": {
		Name: "fabricLinkDownedDelta", Unit: UnitNone,
		Description:  "InfiniBand link_downed added over the window: the link dropped and came back. Over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS in spec.runner.env; n/a with no window, when any port lacks the counter, or when a counter went backwards (a driver reload), never 0. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fabricLinkRcvErrorsDelta": {
		Name: "fabricLinkRcvErrorsDelta", Unit: UnitNone,
		Description:  "InfiniBand port_rcv_errors added over the window. Over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS in spec.runner.env; n/a with no window, when any port lacks the counter, or when a counter went backwards (a driver reload), never 0. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"ethRxCrcErrorsTotal": {
		Name: "ethRxCrcErrorsTotal", Unit: UnitNone,
		Description:  "rx_crc_errors since the counters were last reset (boot or driver load), summed over physical Ethernet interfaces. Evidence: a total says nothing about when, so gate the Delta; n/a when any port lacks the counter",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fabricLinkSymbolErrorsTotal": {
		Name: "fabricLinkSymbolErrorsTotal", Unit: UnitNone,
		Description:  "symbol_error since the counters were last reset, summed over InfiniBand ports. Evidence for the same reason as ethRxCrcErrorsTotal; n/a when any port lacks the counter",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"phyWindowS": {
		Name: "phyWindowS", Unit: UnitSeconds,
		Description:  "seconds between the two counter reads, 0 when no window was configured (the Delta metrics are then n/a). A figure to check that a Delta covers the soak it is meant to",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"phyErrorDetail": {
		Name: "phyErrorDetail", Unit: UnitNone,
		Description:  "the ports whose error counters moved over the window, worst first, with the counters and amounts. A label; omitted when nothing moved",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cablingMismatches": {
		Name: "cablingMismatches", Unit: UnitNone,
		Description:  "interfaces whose LLDP neighbour's chassis or port differs from what the profile expects through FINGERPRINT_PROBE_EXPECTED_LLDP (<interface>=<chassis>|<port>, comma-separated). Emitted only when that variable is set and well formed. n/a when no mismatch was seen but a port could not be verified: no CAP_NET_RAW, no host network namespace, no frame within the timeout, or NIC firmware consuming LLDP. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cablingPortsChecked": {
		Name: "cablingPortsChecked", Unit: UnitNone,
		Description:  "interfaces on which an LLDP frame was received and compared with the expectation. n/a when the runner could not listen at all",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cablingPortsUnverified": {
		Name: "cablingPortsUnverified", Unit: UnitNone,
		Description:  "expected interfaces with no LLDP frame received (raw socket refused, interface absent, silence, or firmware consuming the frames). Gate Equal 0 to require every port verified",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cablingDetail": {
		Name: "cablingDetail", Unit: UnitNone,
		Description:  "the interfaces counted as mismatched or unverified, with the expected and the heard chassis and port. A label; omitted when every port matched",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fecCorrectedBitsDelta": {
		Name: "fecCorrectedBitsDelta", Unit: UnitNone,
		Description:  "bits the FEC corrected on received traffic over the window, summed over the ports read. Read through the ethtool statistics ioctl from the driver's own counter names (mlx5_core and bnxt_en), over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS. n/a with no window, when no port could be read, when any port read lacks the figure on its driver (the ioctl does not carry every figure on every driver), or when a counter went backwards. Corrected bits are the FEC doing its job: compare with fleet peers or gate preFecBer, rather than Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fecPcsSymbolErrorsDelta": {
		Name: "fecPcsSymbolErrorsDelta", Unit: UnitNone,
		Description:  "PCS symbol errors over the window, summed over the ports read. Read through the ethtool statistics ioctl from the driver's own counter names (mlx5_core and bnxt_en), over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS. n/a with no window, when no port could be read, when any port read lacks the figure on its driver (the ioctl does not carry every figure on every driver), or when a counter went backwards. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fecCorrectedBlocksDelta": {
		Name: "fecCorrectedBlocksDelta", Unit: UnitNone,
		Description:  "FEC blocks corrected over the window (bnxt_en only through the ioctl). Read through the ethtool statistics ioctl from the driver's own counter names (mlx5_core and bnxt_en), over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS. n/a with no window, when no port could be read, when any port read lacks the figure on its driver (the ioctl does not carry every figure on every driver), or when a counter went backwards",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fecUncorrectableBlocksDelta": {
		Name: "fecUncorrectableBlocksDelta", Unit: UnitNone,
		Description:  "FEC blocks the code could not correct over the window: frames lost on the wire, the post-FEC error figure. bnxt_en only through the ioctl; mlx5 and ice expose it only over ethtool netlink, which this runner does not speak, so it is n/a there. Read through the ethtool statistics ioctl from the driver's own counter names (mlx5_core and bnxt_en), over the window set by FINGERPRINT_PROBE_PHY_WINDOW_SECONDS. n/a with no window, when no port could be read, when any port read lacks the figure on its driver (the ioctl does not carry every figure on every driver), or when a counter went backwards. Gate Equal 0",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"preFecBer": {
		Name: "preFecBer", Unit: UnitNone,
		Description:  "pre-FEC bit error rate over the window: corrected bits divided by received bits, summed over the ports read, a plain decimal fraction. For mlx5_core the received bits are 8 times rx_bytes_phy, frame octets only, so the rate is slightly overstated. n/a under the rule of fecCorrectedBitsDelta or when no bits were received. Gate LessThanOrEqual a profile-chosen rate",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fecPortsRead": {
		Name: "fecPortsRead", Unit: UnitNone,
		Description:  "physical Ethernet interfaces whose driver is in the FEC name table and whose statistics were read",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fecPortsSkipped": {
		Name: "fecPortsSkipped", Unit: UnitNone,
		Description:  "physical Ethernet interfaces not read for FEC: the driver is not in the table, offers no FEC figure through the ioctl (ice, ionic), or the ioctl failed. Compare with ethPortCount; exclude management NICs with FINGERPRINT_PROBE_PORT_EXCLUDE",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"opticModulesRead": {
		Name: "opticModulesRead", Unit: UnitNone,
		Description:  "pluggable modules whose EEPROM was read and decoded as SFF-8636 (QSFP, QSFP+, QSFP28) or CMIS. n/a when none was, which includes the ioctl being refused. SFP modules are not decoded",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticTempMaxC": {
		Name: "opticTempMaxC", Unit: UnitCelsius,
		Description:  "hottest module temperature in degrees Celsius across the modules read. Read from the module EEPROM through ETHTOOL_GMODULEEEPROM, which the kernel allows only with CAP_NET_ADMIN that the runner does not request: n/a on a runner without it, when no module could be read, or when no module implements the figure",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticVccMinV": {
		Name: "opticVccMinV", Unit: UnitNone,
		Description:  "lowest module supply voltage in volts across the modules read. Read from the module EEPROM through ETHTOOL_GMODULEEEPROM, which the kernel allows only with CAP_NET_ADMIN that the runner does not request: n/a on a runner without it, when no module could be read, or when no module implements the figure",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticRxPowerMinDbm": {
		Name: "opticRxPowerMinDbm", Unit: UnitNone,
		Description:  "weakest per-lane receive power in dBm across SFF-8636 modules read, clamped at -40 for no light. Read from the module EEPROM through ETHTOOL_GMODULEEEPROM, which the kernel allows only with CAP_NET_ADMIN that the runner does not request: n/a on a runner without it, when no module could be read, or when no module implements the figure. CMIS lane data is on page 11h, which the ioctl cannot address",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticTxPowerMinDbm": {
		Name: "opticTxPowerMinDbm", Unit: UnitNone,
		Description:  "weakest per-lane transmit power in dBm across SFF-8636 modules that implement it, clamped at -40. Read from the module EEPROM through ETHTOOL_GMODULEEEPROM, which the kernel allows only with CAP_NET_ADMIN that the runner does not request: n/a on a runner without it, when no module could be read, or when no module implements the figure",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticTxBiasMaxMa": {
		Name: "opticTxBiasMaxMa", Unit: UnitNone,
		Description:  "highest per-lane transmit bias current in milliamps across SFF-8636 modules read. Read from the module EEPROM through ETHTOOL_GMODULEEEPROM, which the kernel allows only with CAP_NET_ADMIN that the runner does not request: n/a on a runner without it, when no module could be read, or when no module implements the figure",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticAlarms": {
		Name: "opticAlarms", Unit: UnitNone,
		Description:  "readings beyond the module's OWN alarm thresholds (module temperature and Vcc, and on SFF-8636 each lane's Rx and Tx power and Tx bias), counted by comparing the reading with the thresholds on page 03h or 02h. Thresholds are read from the module, not held by the runner. Gate Equal 0. Read from the module EEPROM through ETHTOOL_GMODULEEEPROM, which the kernel allows only with CAP_NET_ADMIN that the runner does not request: n/a on a runner without it, when no module could be read, or when no module implements the figure",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticWarnings": {
		Name: "opticWarnings", Unit: UnitNone,
		Description:  "readings beyond the module's own warning but not alarm thresholds. Same source and n/a rule as opticAlarms",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"opticModulesWithoutLaneData": {
		Name: "opticModulesWithoutLaneData", Unit: UnitNone,
		Description:  "modules read for which no lane-level power or bias could be read (CMIS, through the ioctl). The lane figures above exclude them",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"opticDetail": {
		Name: "opticDetail", Unit: UnitNone,
		Description:  "the first readings beyond a module threshold: port, quantity, value, ALARM or warning. A label; omitted when none",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// #547, RETIRED by #701: no runner source emits it any more (guarded by
	// runners/retiredmetrics_test.go), and `burnin compare --drift` answers
	// the question from the telemetry.jsonl artifact with a Theil-Sen slope
	// and its interval. Still registered because images published before the
	// retirement print it, and a stored result must keep reading as Evidence.
	// Never a gate: a threshold on drift would turn a scheduling choice (how
	// long the soak ran) into a hardware verdict.
	"smClockSteadyStateDeltaPct": {
		Name: "smClockSteadyStateDeltaPct", Unit: UnitPercent,
		Description:  "RETIRED; printed only by soak images built before it was replaced by burnin compare --drift over the telemetry.jsonl artifact. Signed split-half drift of the SM clock over the post-warm-up samples: 100·(second-half mean − first-half mean)/max. Evidence, not a gate",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// cpu-bench (#542). The two FMA figures and the four STREAM figures are
	// floors (Min): the worst window describes the part. On GB10 one
	// Cortex-X925 core reads 15.6 GFLOP/s and STREAM about 130-145 GB/s.
	"fmaSingleCoreGflops": {
		Name: "fmaSingleCoreGflops", Unit: UnitGigaflops,
		Description:  "double-precision FMA throughput of ONE core, the highest cpu_capacity core the pod may use: 8 independent chains, median of samples",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fmaAllCoreGflops": {
		Name: "fmaAllCoreGflops", Unit: UnitGigaflops,
		Description:  "the same FMA kernel on every allowed core at once, one pinned thread each, median of samples. Noisier than the single-core figure on a part with heterogeneous clusters",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hostStreamCopyGBs": {
		Name: "hostStreamCopyGBs", Unit: UnitGigabytesPerSecond,
		Description:  "STREAM copy (c = a) over host memory, one pinned thread per allowed core, arrays at least 4x the largest single L3 and 2x the sum of all distinct L3 instances, median",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hostStreamScaleGBs": {
		Name: "hostStreamScaleGBs", Unit: UnitGigabytesPerSecond,
		Description:  "STREAM scale (b = s·c) over host memory, as hostStreamCopyGBs",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hostStreamAddGBs": {
		Name: "hostStreamAddGBs", Unit: UnitGigabytesPerSecond,
		Description:  "STREAM add (c = a + b) over host memory, as hostStreamCopyGBs",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"hostStreamTriadGBs": {
		Name: "hostStreamTriadGBs", Unit: UnitGigabytesPerSecond,
		Description:  "STREAM triad (a = b + s·c) over host memory, as hostStreamCopyGBs; the figure usually quoted",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// Per-core and per-channel (#721). One core that is slow, or that computes a
	// wrong result, is invisible in an all-core median.
	"fmaCoreMinGflops": {
		Name: "fmaCoreMinGflops", Unit: UnitGigaflops,
		Description:  "lowest per-core double FMA throughput over every core the pod may use, each measured alone for a short window (median of samples); the slowest core",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fmaCoreMedianGflops": {
		Name: "fmaCoreMedianGflops", Unit: UnitGigaflops,
		Description:  "median over cores of the per-core double FMA throughput; the denominator of fmaCoreSpreadPct",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fmaCoreSpreadPct": {
		Name: "fmaCoreSpreadPct", Unit: UnitPercent,
		Description:       "how far the slowest core trails the median core in single-core FMA, (median-min)/median; a throttled or faulty core shows here when an all-core figure would not. n/a with fewer than two cores, so gate it RequiredIfMeasurable",
		Aggregation:       AggMax,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"fmaSlowestCore": {
		Name: "fmaSlowestCore", Unit: UnitNone,
		Description:  "the CPU id with the lowest per-core FMA throughput, ties to the lowest id. An identity, not a quantity",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"fmaCoreMismatches": {
		Name: "fmaCoreMismatches", Unit: UnitNone,
		Description:  "number of cores whose FMA result differed from the one most cores returned for the same inputs; the kernel is deterministic, so any is a core computing a wrong answer. The runner exits CPU_BENCH_FAIL on a non-zero value",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"memoryDimmsPopulated": {
		Name: "memoryDimmsPopulated", Unit: UnitNone,
		Description:       "installed memory modules, counted from EDAC dimm entries or else SMBIOS type 17 records (memoryChannelSource says which). n/a where neither is readable, which includes an unprivileged pod on most hosts, as SMBIOS tables are root-only",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"memoryChannelsPopulated": {
		Name: "memoryChannelsPopulated", Unit: UnitNone,
		Description:       "distinct (controller, channel) pairs holding at least one module, from EDAC dimm locations. An unpopulated channel shows here and not in a bandwidth figure per channel. n/a where EDAC publishes no channel layer; SMBIOS carries no portable channel number, so it never feeds this",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"memoryChannelSource": {
		Name: "memoryChannelSource", Unit: UnitNone,
		Description:  "where the module and channel counts came from: edac, smbios or none. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hostStreamPerChannelGBs": {
		Name: "hostStreamPerChannelGBs", Unit: UnitGigabytesPerSecond,
		Description:       "hostStreamTriadGBs divided by memoryChannelsPopulated: what each populated channel delivered. A channel running slow (wrong speed, a degraded rank) lowers it; a missing channel lowers memoryChannelsPopulated instead, so gate both. n/a where the channel count is",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"cpuBenchThreads": {
		Name: "cpuBenchThreads", Unit: UnitNone,
		Description:  "how many CPUs the pod's affinity mask allowed, and so how many threads the all-core phases ran",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpuBenchPerfCore": {
		Name: "cpuBenchPerfCore", Unit: UnitNone,
		Description:  "the CPU id the single-core FMA ran on: the highest cpu_capacity allowed core, ties to the lowest id. An identity, not a quantity",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"streamArrayBytes": {
		Name: "streamArrayBytes", Unit: UnitNone,
		Description:  "bytes per STREAM array: the larger of 4x the largest single L3 instance and 2x the sum of all distinct L3 instances, or 256 MiB where no L3 is published (then streamArrayBasis=fallback)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"streamArrayBasis": {
		Name: "streamArrayBasis", Unit: UnitNone,
		Description:  "\"fallback\" when no L3 size was published and STREAM used a fixed 256 MiB array. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"streamStatus": {
		Name: "streamStatus", Unit: UnitNone,
		Description:  "\"insufficient_memory\" when the RAM headroom guard refused STREAM (three arrays may use at most three quarters of available memory); the hostStream metrics are then absent. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// #543. The triad over cudaMallocManaged memory, worst device. On a part with
	// one physical pool (GB10) it is what unified-memory workloads get, and it is
	// expected to read below device-local bandwidth. n/a only where the device
	// positively reports no managed-memory support.
	"managedMemoryBandwidthGBs": {
		Name: "managedMemoryBandwidthGBs", Unit: UnitGigabytesPerSecond,
		Description:       "STREAM triad bandwidth over cudaMallocManaged memory, median of 20 iterations, worst device. Unmeasurable (n/a) where the device reports no managed-memory support",
		Aggregation:       AggMin,
		ThresholdUse:      ThresholdUseAcceptance,
		MayBeUnmeasurable: true,
	},
	"managedTriadStatus": {
		Name: "managedTriadStatus", Unit: UnitNone,
		Description:  "\"error\" when the managed-memory triad could not measure; managedMemoryBandwidthGBs is then absent and the test's verdict is unchanged. A label; gate on managedMemoryBandwidthGBs instead",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// disk-io's random-read pass (#545): 4 KiB direct reads, randReadQueueDepth
	// in flight, over the file the run wrote. IOPS is a rate with no unit
	// suffix in the grammar, so it reads as dimensionless; it is a floor.
	"randReadIops": {
		Name: "randReadIops", Unit: UnitNone,
		Description:  "4 KiB random reads per second at randReadQueueDepth in flight, direct I/O, counted after a short ramp",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"randReadP99LatencyUs": {
		Name: "randReadP99LatencyUs", Unit: UnitMicroseconds,
		Description:  "99th-percentile latency of the 4 KiB random reads: 1 µs resolution up to 20 ms, then 100 µs steps (reported as the bucket's upper edge) to 2 s, and the slowest read seen beyond that. Every case can only overstate the latency, never clamp a slow tail to a smaller number",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"randReadQueueDepth": {
		Name: "randReadQueueDepth", Unit: UnitNone,
		Description:  "how many random reads were kept in flight; a configuration, recorded so an IOPS figure says what it was measured at",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// #547, fabric-soak's form of the clock drift above, RETIRED with it:
	// fabric-soak now emits its per-window bandwidth as telemetry.jsonl and
	// `burnin compare --drift` fits the slope. Registered for older images.
	"bandwidthSteadyStateDeltaPct": {
		Name: "bandwidthSteadyStateDeltaPct", Unit: UnitPercent,
		Description:  "RETIRED; printed only by fabric-soak images built before it was replaced by burnin compare --drift over the telemetry.jsonl artifact. Signed split-half drift of the completed windows' bandwidth in time order. Evidence, not a gate",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// #540. Identity, not a quantity: compare's node-vs-node check reads it to
	// catch one drive reported by two nodes. burnin sanitize pseudonymises it,
	// because a stable unsalted digest would link every shared result.
	"nvmeSerialDigests": {
		Name: "nvmeSerialDigests", Unit: UnitNone,
		Description:  "comma-separated first 16 hex of SHA-256 over each NVMe serial, controller order; the serial itself is never emitted. Two nodes sharing a digest are one drive seen twice. A label",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// disk-io's sustained write (#723): the last third of the write's
	// one-second windows, past the drive's cache and warm-up.
	"writeSteadyStateMBs": {
		Name: "writeSteadyStateMBs", Unit: UnitMegabytesPerSecond,
		Description:  "mean write throughput over the last third of the write's one-second windows, decimal MB/s: what the drive sustains once its cache is full and the controller is warm. Absent when the write was too short (under six whole seconds) to have one. A floor",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"writeSteadyStateCov": {
		Name: "writeSteadyStateCov", Unit: UnitNone,
		Description:  "coefficient of variation (standard deviation over mean, so 0.1 is 10%) of the throughput across the same last third. A drive that still swings widely there stalls a training step even when the mean is fine. Evidence: a fleet ceiling needs a measured baseline",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	// disk-io's NVMe health (#722): the SMART / Health log, the temperature and
	// the firmware, for every local NVMe controller. A field that could not be
	// read is ABSENT, never zero, and a node-level figure is absent unless every
	// controller supplied it, so a gate on one fails closed on a drive the
	// runner could not ask. The SMART log needs CAP_SYS_ADMIN, which a runner
	// pod does not have by default; the temperature and firmware do not.
	"nvmeSmartDrives": {
		Name: "nvmeSmartDrives", Unit: UnitNone,
		Description:  "how many NVMe controllers had their SMART log read. Evidence for how much of the nvme* health metrics could be established: compare it with nvmeCount rather than reading an absent metric as healthy",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvmeCriticalWarning": {
		Name: "nvmeCriticalWarning", Unit: UnitNone,
		Description:  "the SMART critical-warning bitmask, ORed across controllers and across the readings before and after the test; 0 is no warning. Any bit is a drive reporting spare below threshold, a temperature excursion, degraded reliability, read-only mode or a failed volatile backup. Absent when any controller's log could not be read. host-health declares it n/a on a node it established has no NVMe controller (none in /sys/class/nvme and no PCI function of the NVM Express class), so gate it RequiredIfMeasurable where some nodes carry no NVMe. Gate at 0",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeMediaErrors": {
		Name: "nvmeMediaErrors", Unit: UnitNone,
		Description:  "lifetime media and data-integrity errors summed over controllers, after the test. A counter since manufacture: a used drive may carry a few it has had for a year, so gate on nvmeMediaErrorsDelta for the failing drive and keep this as the history",
		Aggregation:  AggLast,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvmeMediaErrorsDelta": {
		Name: "nvmeMediaErrorsDelta", Unit: UnitNone,
		FaultCounter: true,
		Description:  "media and data-integrity errors the controllers recorded DURING the test, summed. Absent when either reading was unavailable or a counter went down (a reset), because the change is then unknown. disk-io differences it over its measurement, host-health over its observation window; host-health declares it n/a on a node with no NVMe controller, under the same rule as nvmeCriticalWarning. Gate at 0",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeTempC": {
		Name: "nvmeTempC", Unit: UnitCelsius,
		Description:  "hottest NVMe composite temperature seen across controllers, before and after the test. From the SMART log, which reports Kelvin and is converted here, or the unprivileged hwmon reading when the log is unavailable",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeWearPct": {
		Name: "nvmeWearPct", Unit: UnitPercent,
		Description:  "the highest SMART percentage-used across controllers: the drive's own estimate of rated endurance consumed. It may exceed 100",
		Aggregation:  AggMax,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeAvailableSparePct": {
		Name: "nvmeAvailableSparePct", Unit: UnitPercent,
		Description:  "the lowest SMART available-spare percentage across controllers. A floor: the drive raises a critical warning when it falls below its own threshold",
		Aggregation:  AggMin,
		Combination:  CombineMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvmeUnsafeShutdowns": {
		Name: "nvmeUnsafeShutdowns", Unit: UnitNone,
		Description:  "lifetime unsafe-shutdown count summed over controllers. Evidence: it depends on the fleet's power history and a threshold needs a model default",
		Aggregation:  AggLast,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvmeErrorLogEntries": {
		Name: "nvmeErrorLogEntries", Unit: UnitNone,
		Description:  "lifetime count of entries in the controllers' error-information logs, summed. Evidence: not every entry is a drive fault",
		Aggregation:  AggLast,
		Combination:  CombineMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvmeFirmwareRevisions": {
		Name: "nvmeFirmwareRevisions", Unit: UnitNone,
		Description:  "comma-separated controller=firmware-revision pairs, read from sysfs. A label: compare it across nodes in a report rather than gating on it",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nodeReady": {
		Name: "nodeReady", Unit: UnitNone,
		Description:  "the runner's own verdict echoed as true|false, so a stored result carries it next to the evidence. It is a restatement of the exit code, not an independent measurement, and gating on it would ask a threshold to re-derive a decision the operator already has — as a word, which compares as a float64 and fails closed on both of its values",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// host-health's AMD counters (#664). The window counters are the change
	// over the runner's own window, so Sum across windows and ranks, and each
	// is `n/a` on a part whose driver exposes no such interface (an APU with
	// no ras/ block, a kernel that prints no `de` line) — on SOME hardware
	// only, which is why none of them is MayBeUnmeasurable; see eccErrors.
	"amdRasUncorrectedWindow": {
		Name: "amdRasUncorrectedWindow", Unit: UnitNone,
		Description:  "count of NEW uncorrectable amdgpu RAS errors during the window, summed over every block of every card (ras/<block>_err_count `ue`). The lifetime total is eccErrors",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"amdRasDeferredWindow": {
		Name: "amdRasDeferredWindow", Unit: UnitNone,
		Description:  "count of NEW deferred amdgpu RAS errors during the window (ras/umc_err_count `de`): poisoned data not yet consumed, which becomes an uncorrectable error when it is",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"amdBadPagesWindow": {
		Name: "amdBadPagesWindow", Unit: UnitNone,
		Description:  "count of VRAM pages amdgpu added to ras/gpu_vram_bad_pages during the window, any flag (reserved, pending or unreservable), summed over the cards read. host-health prints it, and so does every -rocm runner around its own run (amd_ras.h, #953); a rise fails the node in the runner's own exit code",
		Aggregation:  AggSum,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},

	"amdBadPagesOverThreshold": {
		Name: "amdBadPagesOverThreshold", Unit: UnitNone,
		Description:  "how many amdgpu cards have retired at least the bad-page (RMA) threshold's worth of VRAM pages. The threshold is BURNIN_AMD_BAD_PAGE_THRESHOLD, else the amdgpu.bad_page_threshold module parameter where sysfs can reproduce it (a positive value, or -2: 1 page per 100 MiB of VRAM); with neither it is n/a, never a pass",
		Aggregation:  AggMax,
		Combination:  CombineSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"amdBadPageThreshold": {
		Name: "amdBadPageThreshold", Unit: UnitNone,
		Description:  "the bad-page threshold amdBadPagesOverThreshold compared against, lowest across cards. Configuration, not a measurement",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdBadPageThresholdSource": {
		Name: "amdBadPageThresholdSource", Unit: UnitNone,
		Description:  "where the bad-page threshold came from: env, module-param, either with \"formula\", \"none\", or the invalid environment value that left the gate omitted. A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdPcieLinkBelowMax": {
		Name: "amdPcieLinkBelowMax", Unit: UnitNone,
		Description:  "the amdgpu cards whose link width or speed is below the device's own maximum, as \"<pci> x8<x16 16GT/s<32GT/s\", or \"none\". A LABEL; the gate is pcieLinkWidthDeficit",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdRasDeferred": {
		Name: "amdRasDeferred", Unit: UnitNone,
		Description:  "lifetime deferred amdgpu RAS errors across every card (`de`), as the driver reports it since load. History, not a window count, so evidence",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdBadPagesTotal": {
		Name: "amdBadPagesTotal", Unit: UnitNone,
		Description:  "lifetime count of entries in every card's ras/gpu_vram_bad_pages. History, not a window count, so evidence",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdRasNonzeroBlocks": {
		Name: "amdRasNonzeroBlocks", Unit: UnitNone,
		Description:  "every card and RAS block with a non-zero lifetime count, as \"<pci>/<block> ue:N ce:N de:N\", or \"none\". A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdRasWindowBlocks": {
		Name: "amdRasWindowBlocks", Unit: UnitNone,
		Description:  "every card and RAS block whose counts rose during the window, as \"<pci>/<block> ue+N ce+N de+N\", or \"none\". A LABEL naming where amdRasUncorrectedWindow and amdRasDeferredWindow came from",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},

	"amdVbiosVersion": {
		Name: "amdVbiosVersion", Unit: UnitNone,
		Description:  "the amdgpu vbios_version string, every distinct value across cards joined by \"|\". A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"amdFwVersions": {
		Name: "amdFwVersions", Unit: UnitNone,
		Description:  "the amdgpu fw_version/* table as \"<name>:<0xversion>\" pairs, with every distinct value across cards joined by \"|\". A LABEL",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hostHealthVersion": {
		Name: "hostHealthVersion", Unit: UnitNone,
		Description:  "the shape of the metric set this runner emitted, so a consumer charting these counters over months can tell when the set changed. A schema version of the OUTPUT, saying nothing whatever about the hardware; it parses as a number, which is precisely why it has to be registered",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hostHealthStage": {
		Name: "hostHealthStage", Unit: UnitNone,
		Description:  "the furthest stage the runner reached, streamed as it goes so a process that is OOM-killed or brought down by a Go runtime fatal error still says where it died. On a run that completed it is always \"done\", which is why it is worthless as a gate and valuable as evidence: it only carries information when everything else is missing",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"hostHealthPanic": {
		Name: "hostHealthPanic", Unit: UnitNone,
		Description:  "the one-line summary of a panic the runner recovered from before exiting 3, present only on a run that crashed. It is recorded as a metric as well as in the message because a metric cannot be overwritten by a later stack frame, and the stored result outlives the pod whose log holds the trace",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// redfish-oob (#680): out-of-band readings from a BMC or rack manager over
	// Redfish. Counts of unhealthy parts are the WORST sample (Max); the
	// present-part counts and the flow are floors (Min). No threshold lives in
	// the runner: these are what a profile gates on.
	"psuCount": {
		Name: "psuCount", Unit: UnitNone,
		Description:  "present power supplies (Status.State not Absent) the BMC reported in the redfish-oob window, the FEWEST in any sample. Gate it with GreaterThanOrEqual the number the chassis or shelf is built with: an empty bay reads as one fewer, not as a fault",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"psuUnhealthy": {
		Name: "psuUnhealthy", Unit: UnitNone,
		Description:  "present power supplies whose Status.Health was Warning or Critical, the MOST in any sample of the redfish-oob window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"psuRedundancyDegraded": {
		Name: "psuRedundancyDegraded", Unit: UnitNone,
		Description:  "PowerSupplyRedundancy (or legacy Power.Redundancy) groups reporting Health Warning/Critical or a State of UnavailableOffline, Disabled, Absent or Degraded — a group that can no longer survive the loss of a supply — the MOST in any sample",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"psuImbalancePct": {
		Name: "psuImbalancePct", Unit: UnitPercent,
		Description:  "the worst spread of output power across the delivering supplies of one power subsystem, (max-min)/mean x 100, over every sample of the redfish-oob window. n/a where no subsystem has two supplies reporting OutputPowerWatts",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"powerShelfUnhealthy": {
		Name: "powerShelfUnhealthy", Unit: UnitNone,
		Description:  "PowerEquipment/PowerShelves members whose Status.Health was Warning or Critical, the MOST in any sample",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"powerShelfPowerPeakW": {
		Name: "powerShelfPowerPeakW", Unit: UnitWatts,
		Description:  "the highest total of every power shelf's PowerDistributionMetrics.PowerWatts reading in one sample, over the window. Evidence; the timed readings are the power-shelf.jsonl artifact, which the operator lines up with a Group pulse run (rackPulseShelfPeakW). Omitted when the service has shelves but no reading was read; n/a when it has no power shelf",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Rack readings (#954): judged against the DEVICE'S OWN limits (a
	// Sensor's Thresholds, a PowerSupply's LineInputStatus) or the site's.
	"powerShelfPhaseImbalancePct": {
		Name: "powerShelfPhaseImbalancePct", Unit: UnitPercent,
		Description:  "the worst current imbalance between the phases of any power-shelf input circuit (PowerDistribution.Mains), over every sample of the redfish-oob window: the circuit's own UnbalancedCurrentPercent where it reports one, else (max-min)/mean of PolyPhaseCurrentAmps Line1-3. n/a where no shelf publishes its Mains or no circuit reports more than one phase (a single-phase feed has no imbalance). The limit is the site's: no platform publishes one",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"powerShelfVoltageImbalancePct": {
		Name: "powerShelfVoltageImbalancePct", Unit: UnitPercent,
		Description:  "the worst voltage imbalance between the phases of any power-shelf input circuit, over the redfish-oob window: the circuit's UnbalancedVoltagePercent, else (max-min)/mean of PolyPhaseVoltage line-to-neutral (else line-to-line) readings. A site limit",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"psuInputOutOfRange": {
		Name: "psuInputOutOfRange", Unit: UnitNone,
		Description:  "present power supplies (chassis PowerSubsystem, power-shelf PowerSupplies or legacy Power) whose line input the supply itself reports bad — LineInputStatus LossOfInput or OutOfRange, or a legacy LineInputVoltage outside every declared InputRanges window — the MOST in any sample. n/a where no supply reports LineInputStatus or a bounded legacy range: current PowerSupply InputRanges carry no voltage bounds to compare with",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fanBelowLowerThreshold": {
		Name: "fanBelowLowerThreshold", Unit: UnitNone,
		Description:  "present fans whose reading was below their OWN LowerCritical or LowerFatal threshold (the Sensor a ThermalSubsystem Fan's SpeedPercent names, or a legacy Thermal fan's LowerThresholdCritical/Fatal), the MOST in any sample. n/a where no fan declares a lower threshold",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"sensorsBeyondThreshold": {
		Name: "sensorsBeyondThreshold", Unit: UnitNone,
		Description:  "chassis Sensors whose Reading was past their OWN critical or fatal threshold (below LowerCritical/LowerFatal or above UpperCritical/UpperFatal; a Disabled threshold is ignored), the MOST in any sample. Unlike sensorsCritical it does not wait for the BMC to change Health. n/a where no sensor declares such a threshold",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"chassisPowerMaxW": {
		Name: "chassisPowerMaxW", Unit: UnitWatts,
		Description:  "the highest single Chassis EnvironmentMetrics.PowerWatts reading in the redfish-oob window. Evidence: nested chassis (a rack holding trays) report overlapping totals, so no sum is taken and no limit is implied",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseEvidence,
	},
	"trayCoolantSupplyTempMaxC": {
		Name: "trayCoolantSupplyTempMaxC", Unit: UnitCelsius,
		Description:  "the hottest supply (cold-plate inlet) temperature any chassis ThermalSubsystem CoolantConnector — a tray's own loop, not a CDU's — reported in the redfish-oob window. A site or rack-vendor limit",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"trayCoolantReturnTempMaxC": {
		Name: "trayCoolantReturnTempMaxC", Unit: UnitCelsius,
		Description:  "the hottest return (cold-plate outlet) temperature any chassis ThermalSubsystem CoolantConnector reported in the redfish-oob window. A site or rack-vendor limit",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"fanUnhealthy": {
		Name: "fanUnhealthy", Unit: UnitNone,
		Description:  "present fans (ThermalSubsystem/Fans, or legacy Thermal.Fans) whose Status.Health was Warning or Critical, the MOST in any sample",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"inletTempMaxC": {
		Name: "inletTempMaxC", Unit: UnitCelsius,
		Description:  "the hottest intake temperature (a Sensor or legacy Thermal temperature with PhysicalContext Intake) the BMC reported in the redfish-oob window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"sensorsCritical": {
		Name: "sensorsCritical", Unit: UnitNone,
		Description:  "chassis Sensors whose Status.Health was Critical, the MOST in any sample of the redfish-oob window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"leakDetectorCount": {
		Name: "leakDetectorCount", Unit: UnitNone,
		Description:  "distinct leak detectors the BMC reported (LeakDetectors collections and LeakDetection group excerpts, de-duplicated), the FEWEST in any sample. Gate it with GreaterThanOrEqual the number fitted, so a detector that drops off the bus is not a silent pass",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"leakDetectorsTriggered": {
		Name: "leakDetectorsTriggered", Unit: UnitNone,
		Description:  "leak detectors whose DetectorState was Warning or Critical — a leak — the MOST in any sample of the redfish-oob window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"leakDetectorFaults": {
		Name: "leakDetectorFaults", Unit: UnitNone,
		Description:  "leak detectors reporting no leak but a Status.Health of Warning or Critical (a short, a cut cable): detectors that can no longer see a leak, the MOST in any sample",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cduUnhealthy": {
		Name: "cduUnhealthy", Unit: UnitNone,
		Description:  "ThermalEquipment/CDUs members whose Status.Health was Warning or Critical, the MOST in any sample of the redfish-oob window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"coolantFlowMinLpm": {
		Name: "coolantFlowMinLpm", Unit: UnitLitersPerMinute,
		Description:  "the lowest coolant flow any CoolantConnector (CDU primary or secondary, or a chassis ThermalSubsystem connector) reported in the redfish-oob window. A FLOOR: the worst sample describes the loop",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"coolantDeltaTMaxC": {
		Name: "coolantDeltaTMaxC", Unit: UnitCelsius,
		Description:  "the largest coolant temperature rise across any CoolantConnector (DeltaTemperatureCelsius, or Return minus Supply where only those are reported) in the redfish-oob window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"coolantSupplyTempMaxC": {
		Name: "coolantSupplyTempMaxC", Unit: UnitCelsius,
		Description:  "the hottest coolant supply temperature any CoolantConnector reported in the redfish-oob window",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"selCriticalNew": {
		Name: "selCriticalNew", Unit: UnitNone,
		Description:  "BMC event-log entries (Managers, Systems and Chassis LogServices) with Severity Critical that appeared during the redfish-oob window — entries present when it opened are not counted, by identity rather than by the BMC's clock",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"selWarningNew": {
		Name: "selWarningNew", Unit: UnitNone,
		Description:  "BMC event-log entries with Severity Warning that appeared during the redfish-oob window",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"redfishSamples": {
		Name: "redfishSamples", Unit: UnitNone,
		Description:  "how many polls of the BMC the redfish-oob window took. Gate it with GreaterThanOrEqual to prove the window was covered, not merely opened",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"redfishSampleFailures": {
		Name: "redfishSampleFailures", Unit: UnitNone,
		Description:  "polls in which at least one Redfish read failed. Its readings stand for the resources that answered; gate this Equal 0 to refuse a window with holes in it",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"redfishOffHostLinks": {
		Name: "redfishOffHostLinks", Unit: UnitNone,
		Description:  "links or redirects the BMC returned that named another host, refused and never followed (credentials go to the configured host only). Evidence of a misconfigured or hostile service",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseEvidence,
	},
	"redfishVersion": {
		Name: "redfishVersion", Unit: UnitNone,
		Description:  "the service root's RedfishVersion, e.g. 1.15.0 — a LABEL; gating it compares a version string as a decimal. Use it to explain a result, not to decide one",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"redfishFirmwareInventory": {
		Name: "redfishFirmwareInventory", Unit: UnitNone,
		Description:  "UpdateService/FirmwareInventory as id=version pairs, sorted, the union of a read at each end of the window — a LABEL for drift comparison across nodes, never a gate",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// Component firmware out of band (#955): labels a manifest component
	// gates through <metric>Conformant. Distinct versions, sorted.
	"psuFirmwareVersions": {
		Name: "psuFirmwareVersions", Unit: UnitNone,
		Description:  "distinct PowerSupply.FirmwareVersion values of the present power supplies (PowerSubsystem.PowerSupplies, a power shelf's PowerDistribution.PowerSupplies, or the deprecated Power.PowerSupplies; a supply reachable two ways counted once), sorted. A label. n/a when any present supply reports none, or there is no supply",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"powerShelfFirmwareVersions": {
		Name: "powerShelfFirmwareVersions", Unit: UnitNone,
		Description:  "distinct PowerDistribution.FirmwareVersion values of PowerEquipment/PowerShelves members, sorted. A label. n/a when any shelf reports none, or the service has no shelf",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"cpldFirmwareVersions": {
		Name: "cpldFirmwareVersions", Unit: UnitNone,
		Description:  "distinct FirmwareInventory versions of entries whose Id or Name names a CPLD (Redfish has no CPLD resource; this is the name the inventory gives), sorted. A label. n/a when FirmwareInventory lists none or one has no Version",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"nvswitchFirmwareVersions": {
		Name: "nvswitchFirmwareVersions", Unit: UnitNone,
		Description:  "distinct FirmwareInventory versions of NVSwitch firmware (an entry whose RelatedItem is a Switch, or whose Id or Name names an NVSwitch; InfoROM entries excluded), sorted. A label. n/a when FirmwareInventory lists none or one has no Version",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"psuFirmwareVersionsConformant": {
		Name: "psuFirmwareVersionsConformant", Unit: UnitNone,
		Description:  "1 when every psuFirmwareVersions element is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"powerShelfFirmwareVersionsConformant": {
		Name: "powerShelfFirmwareVersionsConformant", Unit: UnitNone,
		Description:  "1 when every powerShelfFirmwareVersions element is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cpldFirmwareVersionsConformant": {
		Name: "cpldFirmwareVersionsConformant", Unit: UnitNone,
		Description:  "1 when every cpldFirmwareVersions element is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"nvswitchFirmwareVersionsConformant": {
		Name: "nvswitchFirmwareVersionsConformant", Unit: UnitNone,
		Description:  "1 when every nvswitchFirmwareVersions element is in the manifest's allowed set, 0 when any is not; derived by pkg/verdict.ApplyManifest. Gate Equal 1",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"redfishFirmwareComponents": {
		Name: "redfishFirmwareComponents", Unit: UnitNone,
		Description:  "how many firmware components the BMC's FirmwareInventory listed (the union of two reads)",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"redfishFirmwareInventoryUnstable": {
		Name: "redfishFirmwareInventoryUnstable", Unit: UnitNone,
		Description:  "firmware components present in only one of the two FirmwareInventory reads, or reporting a different version in each. Non-zero means a single read would have been incomplete",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	"redfishOemVendors": {
		Name: "redfishOemVendors", Unit: UnitNone,
		Description:  "the vendor names under every Oem property the BMC returned, comma-separated, or none — OEM extensions are passed through as evidence only, never parsed into a gated reading",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	},
	// node-cycle (#764). A PowerCycle or Reboot loop's numbers are written by
	// the operator, which drives the loop; a LinkFlap's by the runner, which
	// flaps the link inside one pod. Failure counts are the verdict's own
	// evidence; the timings are what a profile gates on.
	"cyclesCompleted": {
		Name: "cyclesCompleted", Unit: UnitNone,
		Description:  "power cycles or reboots after which the node returned Ready under a new boot ID and was re-probed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cycleFailures": {
		Name: "cycleFailures", Unit: UnitNone,
		Description:  "completed cycles after which a device, CPU, memory or NVMe drive present in the pre-cycle fingerprint-probe baseline was missing. Any is a Fail",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"cycleReadyMaxS": {
		Name: "cycleReadyMaxS", Unit: UnitSeconds,
		Description:  "the longest any cycle took from its action to the node reporting Ready under a new boot ID",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	// A thermal cycling soak's own metrics (#943), written by the operator,
	// which drives the cycles.
	"thermalCyclesCompleted": {
		Name: "thermalCyclesCompleted", Unit: UnitNone,
		Description:  "thermal cycles (a load window, a cool-down and, with powerCycleTest, a power cycle) after which the post-cycle health check passed",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"thermalSwingMinC": {
		Name: "thermalSwingMinC", Unit: UnitCelsius,
		Description:  "the smallest temperature swing of any thermal cycle: the load window's peak minus the post-cool-down health check's reading. A floor on it says every cycle actually cycled. Absent when no cycle had both readings",
		Aggregation:  AggMin,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"thermalEccGrowth": {
		Name: "thermalEccGrowth", Unit: UnitNone,
		Description:  "how far the health test's lifetime ECC counters (eccUncorrectedLifetime plus remappedRows) grew over its pre-cycling baseline, at the last post-cycle check. Past spec.soak.thermalCycle.maxEccGrowth (default 0) is a Fail",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkFlapsCompleted": {
		Name: "linkFlapsCompleted", Unit: UnitNone,
		Description:  "link flaps (down, hold, up) the node-cycle runner performed on the named interface",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkFlapFailures": {
		Name: "linkFlapFailures", Unit: UnitNone,
		Description:  "link flaps after which the interface did not report carrier and operstate up within the link timeout. Any is a Fail",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkRetrainMaxS": {
		Name: "linkRetrainMaxS", Unit: UnitSeconds,
		Description:  "the longest time, over every flap that retrained, from setting the link up to carrier and operstate up",
		Aggregation:  AggMax,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkRetrainMeanS": {
		Name: "linkRetrainMeanS", Unit: UnitSeconds,
		Description:  "the mean retrain time over every flap that retrained",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseAcceptance,
	},
	"linkErrorsDelta": {
		Name: "linkErrorsDelta", Unit: UnitNone,
		Description:  "rx_errors + tx_errors + rx_crc_errors + rx_frame_errors on the flapped interface, end of the loop minus start, from /sys/class/net/<if>/statistics; omitted where the counters could not be read",
		Aggregation:  AggSum,
		ThresholdUse: ThresholdUseAcceptance,
	},
}

// Lookup returns the registered metric, if this is one the project owns —
// either a name in the registry or a member of one of the bounded message-size
// families (see sweep.go). A vendor-neutral alias (aliases.go) returns its
// canonical metric.
func Lookup(name string) (Metric, bool) {
	m, ok := lookup(ResolveMetric(name))
	return m, ok
}

// IsFaultCounter reports whether the registry marks a metric as a fault
// counter. An unregistered name is not one: nothing is inferred about a metric
// nobody declared.
func IsFaultCounter(name string) bool {
	return registry[name].FaultCounter
}

// SafeToThresholdOn reports whether acceptance may be decided on this metric.
//
// An UNREGISTERED name answers true, which is deliberate and is not a hole in
// the fails-closed rule. The registry is an open world by design (see above): a
// runner may report a measurement this package has never heard of, and its
// author — not this package — knows what it means. Answering false there would
// forbid every threshold on every third-party runner, which pushes authors back
// toward metrics nothing can gate on.
//
// A REGISTERED name that has not been classified answers false. That is the
// opposite default on purpose: a name the project owns but has not thought
// about is our own gap, and this package should not vouch for it. The registry
// test forbids that state, so it should never be reachable in a release.
//
// The intended use is admission-time rejection of a threshold, not verdict-time
// suppression. A metric that is unsafe to threshold on is still worth
// delivering, so nothing here filters what an envelope reports.
func SafeToThresholdOn(name string) bool {
	m, ok := lookup(ResolveMetric(name))
	if !ok {
		return true
	}
	return m.SafeToThresholdOn()
}

// MayBeUnmeasurable reports whether name is registered with
// Metric.MayBeUnmeasurable — legitimately n/a, as a positive claim, on EVERY
// single-device node. An unregistered name answers false, the same
// fail-closed default SafeToThresholdOn uses: this package can only vouch for
// a trait it has actually classified.
//
// This is the property verdict.ValidateThresholdsForKind reads to advise
// RequiredIfMeasurable at authoring time (#405) — SpreadMetrics below is one
// NAMING-shaped subset of it (used by TestSpreadMetricsAreRegisteredCeilings
// to hold every spread to the same registered shape), not the whole trait:
// peerReadBandwidthGBs and peerWriteBandwidthGBs carry the same
// MayBeUnmeasurable=true without being spreads at all.
func MayBeUnmeasurable(name string) bool {
	m, ok := lookup(ResolveMetric(name))
	return ok && m.MayBeUnmeasurable
}

// SpreadMetrics are the cross-device homogeneity spreads: (best − worst) /
// best × 100 across the devices of one window. Every one of them is n/a — a
// positive claim, "nothing to spread across" — on a single-device node, under
// MIG, and on a heterogeneous board, so a threshold on any of them must be
// RequiredIfMeasurable: the default Required fails closed on n/a and would fail
// every healthy single-GPU node forever, on the one phase that is never
// retried. verdict.ValidateThresholdsForKind reads this set to say so at
// authoring time. TestSpreadMetricsAreRegisteredCeilings holds the set to the
// registry: every member registered, Acceptance, Max, Pct.
var SpreadMetrics = []string{
	"sustainedClockSpreadPct",
	"gemmThroughputSpreadPct",
	"fmaThroughputSpreadPct",
	"hostToDeviceBandwidthSpreadPct",
	"fmaNodeSpreadPct",
	"hostStreamTriadNodeSpreadPct",
	"fmaCoreSpreadPct",
	// Across a fabric soak's rails rather than a node's devices, but the same
	// shape and the same trap: n/a on a node with one rail.
	"railBandwidthSpreadPct",
	// Across a node's directed peer links, and across one link's windows
	// (p2p-link-soak). Never n/a in practice — the runner skips below two
	// devices — but the same registered shape.
	"p2pLinkBandwidthSpreadPct",
	"p2pLinkWindowSpreadPct",
}

// IsSpreadMetric reports whether name is one of SpreadMetrics.
func IsSpreadMetric(name string) bool {
	for _, s := range SpreadMetrics {
		if s == name {
			return true
		}
	}
	return false
}

// Registered lists every registered metric name, sorted. Useful for generating
// documentation and for a consumer to discover what it should expect.
//
// It lists the FIXED names only. The per-message-size families are registered
// too — Lookup answers for every member — and are listed by Families, because
// spelling out 33 sizes per family here would bury the names a reader is
// looking for.
func Registered() []string {
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// UnitOf reports the unit a well-formed metric name declares.
//
// It works on unregistered names too: the unit is carried by the name itself,
// which is the entire point of the convention. A name with no recognised suffix
// is dimensionless.
func UnitOf(name string) Unit {
	for _, u := range UnitSuffixes {
		if strings.HasSuffix(name, string(u)) && len(name) > len(u) {
			return u
		}
	}
	return UnitNone
}

// ValidateMetricName enforces the grammar.
//
// It deliberately does NOT require the name to be registered. Rejecting unknown
// metrics would mean a runner could not report a new measurement without a
// release of this package, which would push runner authors toward stuffing data
// into the message string where nothing can threshold on it.
func ValidateMetricName(name string) error {
	if name == "" {
		return fmt.Errorf("metric name must not be empty")
	}
	if r := rune(name[0]); r < 'a' || r > 'z' {
		return fmt.Errorf("metric name %q must be lowerCamelCase (start with a lowercase letter)", name)
	}
	for _, r := range name {
		isLower := r >= 'a' && r <= 'z'
		isUpper := r >= 'A' && r <= 'Z'
		isDigit := r >= '0' && r <= '9'
		if !isLower && !isUpper && !isDigit {
			return fmt.Errorf("metric name %q must be alphanumeric lowerCamelCase; found %q", name, r)
		}
	}
	// If the project owns this name, the registered unit is authoritative and
	// the caller must not have invented a variant that reads the same but means
	// something else.
	if m, ok := lookup(name); ok {
		if got := UnitOf(name); got != m.Unit {
			return fmt.Errorf("metric %q is registered with unit %q but its name declares %q", name, m.Unit, got)
		}
	}
	return nil
}

// ValidateMetrics checks every key in a runner's metric map, reporting all
// offending names rather than only the first — a runner author fixing names
// should not have to rediscover them one release at a time.
func ValidateMetrics(metrics map[string]string) error {
	var bad []string
	for name := range metrics {
		if err := ValidateMetricName(name); err != nil {
			bad = append(bad, err.Error())
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("%s", strings.Join(bad, "; "))
}
