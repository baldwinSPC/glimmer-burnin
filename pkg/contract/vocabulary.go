// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package contract

// THE ACCEPTANCE VOCABULARY — the words a threshold is written in.
//
// These types lived in api/v1alpha1 until the hoist proposed in the GEP-0178
// amendment and tracked as #274. They define what a gate SAYS, which is a
// statement about hardware and not about Kubernetes — but living in the CRD
// package meant pkg/verdict, the shared verdict brain, imported the CRD to get
// its own vocabulary and dragged apimachinery and controller-runtime into every
// consumer. #274 measured that: 0, 0 and 9 Kubernetes modules for contract,
// runner and verdict.
//
// The cost fell hardest exactly where the project can least afford it. GEP-0178
// specifies that a separate, pre-Kubernetes path adopts this brain precisely so a
// bare-metal run and an in-cluster run cannot disagree about the same hardware
// — and that path would have linked controller-runtime it has no cluster to
// use. One brain, two dispatchers, and only one of them is a Kubernetes client.
//
// api/v1alpha1 keeps every one of these names as a type ALIAS, so the CRD wire
// format is unchanged, controller-gen reads the kubebuilder markers here
// (crd generation already scans the whole module), and no caller had to change
// to keep compiling. The window for doing it this cheaply was open because no
// external consumer had adopted pkg/verdict yet: the only external consumer
// imports only pkg/contract today, so there were zero callers to break. It
// would not have stayed open.
//
// hack/invariants/kubernetesfree_test.go is the ledger that now enforces the
// result rather than asserting it in prose.

// TestKind is a well-known category. The kind selects the default runner image
// and result parser; Runner may override the image. Unknown kinds are allowed
// (custom runners) but get no built-in parsing.
type TestKind string

const (
	KindGPUBurn TestKind = "gpu-burn" // Node: sustained FP compute + ECC watch

	// KindComputeSmoke is a Node-scope BURST: one arch-correct block-scaled
	// NVFP4 GEMM, checked against a host reference, in milliseconds.
	//
	// It is deliberately not a soak, and it is the only kind that IGNORES
	// DurationSeconds as a runtime budget — see BurstOnly. What it proves is
	// that the real FP4 tensor-core instruction path executed on this part and
	// produced the right answer; that is a correctness statement, and holding
	// the same GEMM in a loop for two minutes would not make it a stronger one.
	// It would make it a worse soak than the kinds that exist to be soaks:
	// thermal-soak and gpu-burn both run on the shared duration-honouring load
	// wrapper, and clockprobe holds a load specifically to judge sustained
	// clocks. Converging compute-smoke onto that wrapper would duplicate all
	// three and leave the fleet with no cheap correctness gate at all.
	//
	// So: one kind, one job. Pair it with a soak in a profile when a profile
	// wants both — which is what config/samples/node-acceptance.yaml does.
	KindComputeSmoke TestKind = "compute-smoke"

	KindDCGMDiag TestKind = "dcgm-diag" // Node: NVIDIA DCGM diagnostics

	// KindXPUDiag wraps Intel XPU Manager's `xpu-smi diag` — the vendor's own
	// deployment/hardware diagnostic suite, the same role dcgm-diag fills for
	// NVIDIA. See docs/dev/spike-intel-xpu-manager.md (#172).
	//
	// UNVERIFIED: nobody on this project has Intel Data Center GPU hardware.
	// The runner in runners/xpu-diag builds, and its pure exit-code/JSON
	// decision logic is unit-tested against the vendor's documented schema —
	// but it has never run against a real device, has no published image tag,
	// and pkg/runnerimages carries no default for it deliberately. A
	// BurnInTest naming this kind fails at plan time unless spec.runner.image
	// is set explicitly, which is the existing behaviour for exactly this
	// situation. Do not treat its existence here as a verified capability;
	// treat it as construction completed ahead of verification, per the
	// spike's own recommendation.
	KindXPUDiag TestKind = "xpu-diag"

	// KindRVSDiag wraps AMD's ROCm Validation Suite (`rvs`) — the vendor's own
	// diagnostic modules, the role dcgm-diag fills for NVIDIA. Vendor-named on
	// purpose, for the same reason: the suite is AMD's artifact and the verdict
	// is AMD's opinion about AMD silicon.
	//
	// UNVERIFIED on hardware: the runner in runners/rvs-diag builds and its
	// decision logic is tested against fixtures built from RVS's documented
	// result schema, but it has not run against a real part, has no published
	// image, and pkg/runnerimages carries no default for it. The image builds
	// RVS from source at a pinned commit and carries it, with its licence
	// texts (MIT, NCSA) and the distro libpci it links, minus the babel module; see
	// runners/rvs-diag/README.md, "Licensing".
	KindRVSDiag TestKind = "rvs-diag"

	KindThermalSoak TestKind = "thermal-soak"   // Node: hold load, assert no throttle/trip
	KindNCCL        TestKind = "nccl"           // Pair/Group: all-reduce bus-bandwidth over the fabric
	KindIBWriteBW   TestKind = "ib-write-bw"    // Pair: perftest ib_write_bw across the RDMA link
	KindGPUDirect   TestKind = "gpudirect-rdma" // Pair: GPUDirect RDMA path validation

	// KindTCPBaseline is a Pair-scope plain-TCP throughput measurement.
	//
	// It exists to answer the question that always follows an RDMA failure: is
	// the FABRIC broken, or is this node's networking broken in general? The
	// RDMA runners need /dev/infiniband, memlock headroom and a working verbs
	// stack, and a misconfiguration in any of those reports a fabric fault that
	// is really a configuration fault. A plain TCP test over the same pair
	// separates the two in seconds.
	//
	// It is the only fabric-adjacent kind that needs no accelerator and no RDMA
	// hardware at all, which makes it the natural first test in a profile and
	// the natural thing to reach for when something else fails.
	//
	// Its runner carries a MANAGEMENT-PATH GUARD and will skip or error rather
	// than load the interface carrying the node's default route: a burn-in that
	// saturates the path the cluster is managed through takes the fleet out
	// while measuring it.
	KindTCPBaseline TestKind = "tcp-baseline"

	// KindMemoryBW is a Node-scope memory-bandwidth measurement: device-local
	// STREAM-style bandwidth plus the host<->device and device<->device copy
	// paths (memoryBandwidthGBs, hostToDeviceBandwidthGBs,
	// deviceToHostBandwidthGBs, deviceToDeviceBandwidthGBs).
	//
	// It exists as its own kind because a bandwidth shortfall and a compute
	// shortfall have different root causes and different remediations: a part
	// that computes at full rate but reads memory at half rate is usually a
	// link, a seating, or a downgraded PCIe/NVLink negotiation, not a bad die.
	// Folding it into gpu-burn would report one number for two faults.
	KindMemoryBW TestKind = "memory-bw"

	// KindDiskIO is a Node-scope storage measurement: sequential throughput and
	// operation latency against a site-declared path, with the page cache
	// bypassed.
	//
	// Storage is otherwise unmeasured by this suite, and on an AI node it is not
	// a minor subsystem: checkpoint writes, dataset streaming and shared-
	// filesystem reads are where a training run stalls when the NVMe underneath
	// it is degrading. A drive with a thermal-throttling controller passes every
	// other test here.
	//
	// Its runner is standard-library-only, which is a LICENSING decision: fio,
	// IOR and elbencho are all GPL, and a copyleft dependency would make this
	// project unpublishable.
	//
	// It writes, so its safety rules are part of the kind: no declared path
	// means no test, it only ever writes a file it created, and it refuses a
	// write that would leave the filesystem near full.
	KindDiskIO TestKind = "disk-io"

	// KindFabricSoak is a Pair-scope RDMA link soak: the same measurement
	// ib-write-bw takes, iterated over hours.
	//
	// ib-write-bw answers "does this link work right now" and passes on a link
	// with a marginal optic, a badly seated cable, or a transceiver that fails
	// once it is warm. Those present in production as a slow training job or an
	// occasional collective timeout rather than as a link that is down, and they
	// are found by running the fabric for hours.
	//
	// What it reports is not the peak: the WORST window, the spread across
	// windows, the count of iterations that failed, and the port error-counter
	// delta measured across the run rather than the NIC's lifetime total.
	KindFabricSoak TestKind = "fabric-soak"

	// KindFabricBW is a Pair-scope link bandwidth and latency measurement
	// through libfabric (fabtests fi_rdm_bw / fi_rdm_pingpong), over whichever
	// provider the node lands on — verbs, efa, cxi, tcp, or an Ultra Ethernet
	// provider — rather than over verbs only, as ib-write-bw is. The provider
	// is reported as evidence, and the link fails when it differs from
	// BURNIN_FABRIC_EXPECT_PROVIDER: a node whose fast provider did not load
	// falls back to tcp and still "works". Each end also reports what the port
	// under its libfabric domain negotiated, from sysfs (#685).
	KindFabricBW TestKind = "fabric-bw"

	// KindFingerprintProbe reports what the hardware says about itself: PCI
	// vendor and device IDs read from a read-only sysfs mount.
	//
	// Every other way this operator learns a node's identity depends on
	// something else having described it — a device plugin's labels, or the
	// extended resources it advertises. Both are silent on a node where the
	// plugin never came up, and there the node simply looks like it has no
	// accelerator. PCI IDs are reported by the device over a bus and need no
	// software to have chosen to describe it.
	//
	// Its output is EVIDENCE. The runner has no failure path: it passes when it
	// could look and skips when it could not. A count may be gated; an identity
	// string may not, and pkg/contract marks them so the linter says so.
	KindFingerprintProbe TestKind = "fingerprint-probe"

	// KindHostHealth is a Node-scope read of host- and driver-side fault
	// counters over the test window (xidEvents, pcieReplayErrors,
	// nicLinkDownEvents, remappedRows, eccUncorrectedLifetime).
	//
	// It is passive: it applies no load and measures no throughput, so it is
	// cheap enough to run alongside every profile. Its value is that these
	// counters move while every performance test still passes — a link
	// retraining or a row being remapped is a part on its way out, and this is
	// the kind that turns that into an acceptance signal rather than something
	// discovered after the node is in production.
	KindHostHealth TestKind = "host-health"

	// KindClockProbe is a Node-scope sustained-clock-under-load gate: it holds
	// a known load and asserts the accelerator actually sustains its clocks
	// (sustainedClockPct, smClockMHz, memClockMHz against ratedBoostClockMHz).
	//
	// This is the most important kind added in this revision. It catches a GPU
	// pinned in a low P-state that reports perfectly healthy utilization — the
	// node looks busy, every liveness and health check passes, and it simply
	// runs at a fraction of its rated speed. On GB10 this is the USB-C
	// Power-Delivery failure mode: an under-spec or degraded PD supply, or a
	// cable negotiating a lower contract, silently caps the power budget and
	// the part clocks down. Most of the suite is blind to it — compute-smoke
	// passes, dcgm-diag passes, memory-bw passes — because every one of them
	// asserts correctness or health, and none of them asserts speed. A fleet
	// with this fault delivers correct results, slowly, forever, and the loss
	// shows up only in the training-job wall-clock.
	//
	// thermal-soak is the exception: it applies a sustained-clock floor of its
	// own (default 60% of rated boost) and fails below it, and a wedge lands
	// well under that. So this kind is not the only thing that can catch a
	// wedge; what it adds is cost and attribution. It is a ~60s enrollment
	// gate against a soak measured in tens of minutes, and it isolates the
	// clock signal so a wedge is reported AS a wedge — pdWedgeSuspected,
	// throttleClassification, powerLimitRatioPct — rather than as a soak that
	// did not pass. That thermal-soak fires on a genuinely wedged part is
	// inferred from its source, not yet observed on wedged hardware.
	//
	// Two rules follow from the failure mode and belong in the runner, not
	// here: the probe must warm up before sampling (an unwarmed part is
	// legitimately at idle clocks), and it must error (exit 3) rather than
	// fail where it cannot read a rated clock, since a missing nameplate is an
	// unjudged part, not a slow one — nor a Skip, which needs positive
	// evidence that the test does not apply.
	KindClockProbe TestKind = "clockprobe"

	// KindMemoryStress is a Node-scope HOST memory stress test: it exercises
	// system RAM and reports hardware incidents and miscompares
	// (memoryErrors, miscompares, iterationsCompleted).
	//
	// Host DIMM faults present as accelerator flakiness — a corrupted staging
	// buffer becomes a wrong answer that looks like a bad GPU — so accepting a
	// node means accepting its host memory too.
	//
	// The sanctioned tool is stressapptest (Apache-2.0). stress-ng and fio are
	// GPL and cannot ship in a runner image; see the licensing rules in
	// CLAUDE.md before substituting a tool here.
	KindMemoryStress TestKind = "memory-stress"

	// KindMemoryRetention is a Node-scope HOST memory RETENTION test: it
	// writes a pattern into a region of host memory, holds it UNTOUCHED for
	// the bulk of its duration, then reads it back — a memtest86+-shaped
	// bit-fade test (not memtest86+ itself, which needs a reboot and cannot
	// run inside either of this project's container dispatchers; see
	// docs/vendors/nvidia.md).
	//
	// KindMemoryStress pounds a region with continuous read/write traffic and
	// catches faults that show up UNDER ACCESS. A weak DRAM cell that loses
	// its charge over time never gets the chance to fail that way: continuous
	// access refreshes every cell as a side effect of testing it. This kind
	// exists because that is a structural blind spot, not a tuning knob —
	// holding a pattern untouched is the one thing continuous-access testing
	// cannot do.
	//
	// Entirely vendor-neutral: no accelerator is touched, and the runner is a
	// CGO-free Go binary with no external tool of any kind.
	KindMemoryRetention TestKind = "memory-retention"

	// KindVRAMPattern is a Node-scope DEVICE memory pattern test (#649): it
	// sizes a working set from each accelerator's free memory at start (by
	// default 90% of it, less a fixed 512 MiB reserve), writes walking-ones,
	// walking-zeros, checkerboard, address-in-address, seeded random and a
	// held retention pattern over all of it, and reads every word back on the
	// device.
	//
	// The soak kinds check that a GEMM keeps agreeing with itself, but their
	// default working set is about 1 GiB — about 1% of a 96 GB part — so a
	// stuck bit, a coupling fault or an aliased address line in the rest of
	// device memory passed every test this project shipped. This kind exists
	// for that memory. It reports vramMiscompares (gate Equal 0) and
	// vramCoveragePct (gate a floor) so a run that quietly tested a sliver
	// cannot pass as a full-memory test.
	KindVRAMPattern TestKind = "vram-pattern"

	// KindPCIeLinkSoak is a Node-scope soak of each accelerator's HOST LINK
	// (#942): it holds host-to-device and device-to-host copies on every
	// allocated device for its window while reading the link's current speed
	// and width against what both ends are capable of, and the AER counters at
	// both ends, from sysfs — every reading taken while a copy is in flight.
	//
	// PCIe faults (a link retraining down, a correctable-AER storm, an
	// uncorrectable error) often appear only after sustained traffic and heat,
	// and memory-bw measures the link once while host-health reads the
	// counters once. The runner fails a confirmed downgrade, an uncorrectable
	// AER error, a corrupted copy or a fatal kernel-log line on a device under
	// test; it reports pcieBandwidthMinGBs (gate a floor calibrated per
	// platform) and pcieAerCorrectablePerHour (gate a ceiling).
	KindPCIeLinkSoak TestKind = "pcie-link-soak"
	// KindGPUDirectStorage is a Node-scope GPUDirect Storage soak (#944): it
	// writes a file from GPU memory to an NVMe (local or NVMe-oF) filesystem
	// and reads it back into GPU memory through cuFile, verifies every word
	// both on the device and with an independent host O_DIRECT read, and
	// reports each device's minimum bandwidth, latency and errors.
	//
	// It REFUSES (Error) when the direct path is unavailable — cuFile's
	// compatibility mode bounces through host memory, measures a memcpy, and
	// would certify a path that is not there. cuFile is an NVIDIA
	// redistributable, so the image ships none: the runner loads the HOST's
	// libcufile from a hostPaths mount (runners/gpudirect-storage/README.md).
	KindGPUDirectStorage TestKind = "gpudirect-storage"

	// KindGemmSweep is a Node-scope GEMM across PRECISIONS, one execution per
	// precision, selected by the `precision` variant axis.
	//
	// compute-smoke proves one thing precisely: that a GB10's NVFP4
	// block-scaled path executes and produces correct numbers. That narrowness
	// is deliberate and stays — but it leaves the rest of the compute surface
	// unmeasured. A part can pass FP4 and fail FP64. Tensor-core paths and
	// CUDA-core paths are different silicon and fail independently, and
	// precision-specific defects are exactly what an acceptance suite should
	// find before a training run does.
	//
	// It is ONE kind with a variant axis rather than five kinds, because the
	// question "does this part compute correctly at precision X" is one question
	// asked five times. The runner reads BURNIN_VARIANT_PRECISION; the
	// controller never interprets it.
	//
	// Thresholds are PER VARIANT and are not interchangeable: an FP4 throughput
	// floor and an FP64 throughput floor are different numbers about different
	// hardware paths, and a single floor across them would be meaningless.
	KindGemmSweep TestKind = "gemm-sweep"

	// KindPowerSwing is a Node-scope power-delivery TRANSIENT probe: it shares
	// thermal-soak's and gpu-burn's engine (soak_core.cuh) but, instead of
	// holding the load, alternates it on a period and watches the seconds
	// right after each ramp for a clock dip or a fresh throttle reason.
	//
	// thermal-soak catches a cooling fault — the die, the heatsink and the
	// chassis all reach steady state, and a part that cannot hold clock or
	// stay out of protective throttling once they have is unwell. It says
	// nothing about a TRANSIENT: a VRM that cannot slew fast enough to keep up
	// with a sudden load step, or a PSU that sags for a few hundred
	// milliseconds when several GPUs ramp together. Neither shows up in a
	// figure averaged, or even sampled at its worst, over a multi-minute
	// sustained hold — both show up only in the instant right after the load
	// changes, which a sustained soak's own sampling cadence is not aimed at.
	//
	// It is deliberately THRESHOLDLESS on everything but correctness
	// (miscompares, nonfinite): nobody has yet watched a real VRM/PSU
	// transient on this project's own fleet, so there is no calibrated floor
	// for the worst post-ramp clock or ceiling for the peak post-ramp power to
	// gate on. See runners/power-swing/power_swing.cu's header comment.
	KindPowerSwing TestKind = "power-swing"

	// KindP2PLinkSoak is a Node-scope soak of the GPU-to-GPU PEER LINKS
	// (NVLink, XGMI/Infinity Fabric, or P2P over a PCIe switch) between every
	// pair of the node's accelerators (#941). It round-robins peer copies over
	// every directed link for the whole window, verifies every word that
	// crosses, and reports the worst link's bandwidth floor, the spread
	// across links and over time, and the link error counters.
	//
	// memory-bw measures the peer matrix once; nccl measures a collective
	// that hides which link is slow. Neither holds the links for hours and
	// names the one that degraded. A word arriving corrupted is a Fail; a
	// pair with no peer path is an Error naming it. See
	// runners/p2p-link-soak/README.md.
	KindP2PLinkSoak TestKind = "p2p-link-soak"

	// KindCPUBench is a Node-scope measurement of the HOST CPU (#542): double
	// FMA throughput on the highest-capacity core alone and on every allowed
	// core (fmaSingleCoreGflops, fmaAllCoreGflops), and STREAM
	// copy/scale/add/triad bandwidth over arrays four times the largest single
	// L3 (hostStream*GBs).
	//
	// On an APU or a Grace part the CPU shares one memory system with the
	// accelerator, so host compute and host memory bandwidth are part of
	// accepting the node, and a lost performance cluster or an untrained memory
	// channel passes every accelerator test. Vendor-free: no accelerator is
	// touched. It must never overlap a GPU test on an APU (#534).
	KindCPUBench TestKind = "cpu-bench"

	// KindCPUSoak is a Node-scope SUSTAINED load on the host CPU (#760): one
	// worker per allowed CPU, each running a deterministic integer and FMA
	// kernel whose answer is checked against a reference on every iteration,
	// for the whole window. cpu-bench measures how fast the cores are; this
	// asks whether they stay correct and keep their throughput while hot,
	// which is what a mixed-load stage needs beside a GPU soak. It reports the
	// miscompares and the worst window's throughput as a share of the best.
	KindCPUSoak TestKind = "cpu-soak"

	// KindDiskSoak is a Node-scope SUSTAINED storage load (#760): write, fsync
	// and read back a file of its own under a declared path, with the page
	// cache bypassed, pass after pass for the whole window, verifying every
	// block it reads. disk-io measures throughput once; this finds the drive
	// that slows or corrupts once its controller is warm. Same safety rules as
	// disk-io: no declared path means no test, and it only writes a file it
	// created.
	KindDiskSoak TestKind = "disk-soak"

	// KindHPLMxP is a rack-level sustained MIXED load (#684): an HPL-MxP
	// class solve — a low-precision LU factorisation followed by FP64
	// iterative refinement — distributed across every accelerator of every
	// target node, repeated until the duration budget is spent.
	//
	// It is the one kind that drives CPUs, accelerators, memory and the
	// interconnect TOGETHER across many nodes, which is the worst case for a
	// room's power and cooling and a load no single-node kind can produce: a
	// rack whose PDUs, CDUs or busbars hold eight nodes at full thermal-soak
	// can still trip when the same eight are also driving the fabric and
	// the host memory system in lock-step. Group scope is its native form;
	// Node scope runs the same solve over one node's accelerators.
	//
	// Its correctness signal is the RESIDUAL, and a residual failure is a
	// hardware verdict (exit 1): the solve completed and produced a wrong
	// answer somewhere in the collective. Throughput (hplMxpGflops) is a
	// figure for a profile's thresholds to judge; there is no calibrated
	// floor yet. Per-node power and temperature over the window are reported
	// by every rank so a group result names the hottest tray.
	//
	// The vendor-neutral name is deliberate (see nccl): it names the
	// measurand, a mixed-precision dense solve with a residual check. The two
	// images reach it differently: runners/hpl-mxp-rocm wraps rocHPL-MxP, and
	// runners/hpl-mxp (NVIDIA) runs this project's own CUTLASS-based solver,
	// because every upstream NVIDIA implementation links cuBLAS, which a
	// runner image may not redistribute.
	KindHPLMxP TestKind = "hpl-mxp"

	// KindRedfishOOB is a Node-scope OUT-OF-BAND read (#680): the runner talks
	// to a BMC or rack manager over Redfish, not to the node's devices, and
	// polls power-supply, power-shelf, fan, sensor, CDU, coolant and
	// leak-detection state for its window, plus firmware inventory and the
	// BMC's event logs. Every in-band runner is blind to PSU redundancy, a
	// coolant loop running short, or a leak detector tripping; this is the kind
	// that turns those into acceptance signals.
	//
	// It decides nothing itself — every reading is a metric and the profile's
	// thresholds decide — and it applies no load, so it is not a sustained-load
	// kind. Credentials come from a Secret labelled
	// burnin.glimmer.ai/bmc-credential: "true"; see spec.redfish.
	KindRedfishOOB TestKind = "redfish-oob"

	// KindNodeCycle CYCLES a node (#764): a Redfish power cycle or an in-band
	// OS reboot, N times, each followed by waiting for the node to return
	// Ready and re-running the fingerprint probe to compare inventory — or a
	// link-flap loop on one named, non-management interface. Cold boots and
	// retrains are where a marginal DIMM, riser or accelerator fails to
	// enumerate, and no soak ever finds those. Disruptive by design, so it is
	// refused unless the operator was started with that method allowed
	// (--allow-node-cycling), and an action only ever runs on a cordoned
	// node. See spec.cycle and runners/node-cycle/README.md.
	KindNodeCycle TestKind = "node-cycle"
	KindCustom    TestKind = "custom" // any image; no built-in parsing
)

// BuiltInKinds are the kinds whose runner image, result parser and metric names
// THIS PROJECT owns. They are the closed half of a deliberately open enum:
// TestKind accepts any string, so a site can point its own image at the runner
// contract without a release of this operator, and KindCustom exists to say so
// explicitly.
//
// The distinction has one consumer and it is worth the hand-kept list. A
// threshold naming a metric pkg/contract has never heard of is unremarkable on
// somebody else's runner — the registry is an open world precisely so a
// third-party measurement can be gated on — but on one of these kinds it is
// either a registry entry this project forgot or a gate no runner will ever
// satisfy. Only the second reading is dangerous, and neither is decidable
// without knowing whose runner is about to be asked. See
// verdict.ValidateThresholdsForKind.
//
// ADD A NEW KIND HERE when you add its constant above.
// TestBuiltInKindsCoversEveryDeclaredKind fails otherwise.
var BuiltInKinds = []TestKind{
	KindGPUBurn,
	KindComputeSmoke,
	KindGemmSweep,
	KindDCGMDiag,
	KindXPUDiag,
	KindRVSDiag,
	KindThermalSoak,
	KindPowerSwing,
	KindP2PLinkSoak,
	KindNCCL,
	KindIBWriteBW,
	KindGPUDirect,
	KindTCPBaseline,
	KindMemoryBW,
	KindDiskIO,
	KindFabricSoak,
	KindFabricBW,
	KindFingerprintProbe,
	KindHostHealth,
	KindClockProbe,
	KindMemoryStress,
	KindMemoryRetention,
	KindVRAMPattern,
	KindPCIeLinkSoak,
	KindGPUDirectStorage,
	KindCPUBench,
	KindCPUSoak,
	KindDiskSoak,
	KindHPLMxP,
	KindRedfishOOB,
	KindNodeCycle,
}

var builtInKinds = func() map[TestKind]bool {
	m := make(map[TestKind]bool, len(BuiltInKinds))
	for _, k := range BuiltInKinds {
		m[k] = true
	}
	return m
}()

// IsBuiltIn reports whether this project ships the runner for this kind.
//
// KindCustom answers false because that is what it means, and an UNRECOGNISED
// string answers false too — a kind this operator has never heard of is somebody
// else's runner by definition, and guessing otherwise would apply this project's
// expectations to an image it has never seen. Nothing that fails closed depends
// on this answer; it only decides how much advice an author is owed.
func (k TestKind) IsBuiltIn() bool {
	return builtInKinds[k]
}

// BurstOnly reports whether this kind's runner does one bounded burst of work
// and therefore does NOT use DurationSeconds as a runtime budget.
//
// The operator injects BURNIN_DURATION_SECONDS into every runner at every
// scope, and every runner in this repository reads it — except compute-smoke,
// whose GEMM finishes in milliseconds no matter what it is asked for. That was
// silently true for a long time while a shipped sample asked the kind for 120
// seconds and got milliseconds (issue #25), which is the shape of dishonesty
// this method exists to make impossible: the fact is now declared, the sample
// guard in api/v1alpha1/samples_test.go refuses a duration on such a kind, and
// runners/pins_test.go refuses the reverse — a kind claiming to honour a
// duration whose runner source never reads the variable.
//
// DurationSeconds is not meaningless for a burst kind: it still bounds the
// POD, via the deadline the reconciler derives from it, so an image that hangs
// before reaching its kernel is still killed. What it does not do is decide how
// long the test runs. Setting it on a burst kind therefore states a deadline
// and nothing else, and a profile author who meant "burn this node in for two
// minutes" wants a soak kind instead.
//
// KindCustom is never burst-only: the whole point of it is an image this
// project knows nothing about, and claiming its runner ignores a duration would
// be a guess about somebody else's code.
// KindFingerprintProbe is burst-only for a different reason from
// KindComputeSmoke: not because the work is a bounded burst, but because there
// is no work at all. It reads sysfs once. Holding a node for two minutes to
// re-read the same immutable file would occupy hardware and measure nothing —
// so a profile that wants both an identity and a soak pairs it with a soak
// kind, exactly as it would with compute-smoke.
//
// KindNodeCycle is burst-only because its length is a COUNT, not a window:
// spec.cycle.cycles boots or flaps, each as long as the hardware takes.
func (k TestKind) BurstOnly() bool {
	return k == KindComputeSmoke || k == KindFingerprintProbe || k == KindNodeCycle
}

// sustainedLoadKinds are the kinds whose runner deliberately HOLDS a load for
// the length of its window, rather than measuring something and stopping.
//
// ADD A NEW KIND HERE, or to the list in the test, when you add its constant
// above. TestEveryKindDeclaresWhetherItHoldsLoad fails otherwise, because
// forgetting is the failure mode that matters: a new soak kind that nobody
// classified is a soak that gets drained.
var sustainedLoadKinds = map[TestKind]bool{
	// The shared duration-honouring load wrapper (runners/*/soak_core.cuh).
	KindThermalSoak: true,
	KindGPUBurn:     true,

	// Shares the SAME load wrapper and therefore the same real GEMM heat
	// during every ON phase, even though the load itself alternates rather
	// than holding. A node-local thermal watchdog seeing the resulting
	// repeated heat spikes must read them as this test working, not as a
	// cooling fault — the same reason KindThermalSoak is here, applied to a
	// duty cycle instead of a continuous hold.
	KindPowerSwing: true,

	// Holds a known, steady, clock-bound load for its whole window — that is
	// how it judges sustained clocks at all. Short, but short is not cool: on a
	// chassis that has already heat-soaked it reaches the trip point too.
	KindClockProbe: true,

	// The same RDMA measurement ib-write-bw takes, iterated over HOURS, and it
	// exists specifically to find the parts that fail once they are warm.
	KindFabricSoak: true,

	// Peer copies over every NVLink/XGMI link back to back for the whole
	// window: the link PHYs, the switches and the copy engines all run hot,
	// and that is the condition a marginal lane fails in.
	KindP2PLinkSoak: true,

	// stressapptest for the whole window. Host RAM rather than the
	// accelerator — which matters here rather than exempting it, because the
	// watchdog reading this declaration judges the host CPU package too.
	KindMemoryStress: true,

	// Streams the whole working set — nearly all of device memory — through
	// write and read passes for its window, which is real HBM/GDDR traffic and
	// real heat; the retention pause is a few seconds of a round, not the
	// shape of the run.
	KindVRAMPattern: true,

	// Copies at full link rate on every device for its whole window, which is
	// real heat in the copy engines, the host bridge and any switch between —
	// the heat the kind exists to find link faults under.
	KindPCIeLinkSoak: true,

	// Every allowed core under FMA and then STREAM load for most of its window:
	// the CPU package gets hot, which is what a node-local watchdog must read as
	// this test working (#542).
	KindCPUBench: true,

	// Every allowed core under a checked integer/FMA kernel for the whole
	// window: the CPU package is held hot on purpose.
	KindCPUSoak: true,

	// Levels 3 and 4 run DCGM's targeted_stress and sm_stress plugins for
	// ~15 minutes, and the level is a runner env var. Whether THIS execution
	// drives load is therefore not a property of the kind — so it is declared
	// by its worst case, because the operator must not read a runner's
	// environment to decide what a kind is.
	KindDCGMDiag: true,

	// UNVERIFIED (#172), declared true by the SAME reasoning as KindDCGMDiag
	// rather than by measurement: xpu-smi diag's higher levels run
	// compute/memory-bandwidth-shaped subtests, escalating with level, the
	// same documented shape as DCGM's stress plugins — and this project has
	// no Intel Data Center GPU to confirm how much heat that actually puts
	// into the part. Declared by the worst-case reading on purpose: the risk
	// of wrongly saying true is a soak drained too gently around a real load;
	// the risk of wrongly saying false is a thermal watchdog misreading this
	// runner's own heat as a cooling fault. Revisit once real hardware exists
	// to measure instead of infer.
	KindXPUDiag: true,

	// UNVERIFIED, declared true by the worst case like KindDCGMDiag: the
	// opt-in stress modules (gst, iet, tst) drive the part to a power or
	// temperature target, and a runner must not be read as cooling-fault
	// evidence by the thermal watchdog on the strength of a level that happens
	// to omit them.
	KindRVSDiag: true,

	// The whole point of the kind: every accelerator of every target node at
	// full dense-solve load, repeated for the window (#684).
	KindHPLMxP: true,
}

// DrivesSustainedLoad reports whether this kind's runner holds the part under
// deliberate load for its window, rather than taking a measurement and stopping.
//
// It exists for ONE consumer: the heat declaration the operator writes on a node
// it is loading (AnnotationHeatExpectedKey()), which tells a node-local thermal
// watchdog that a trip here is the test working rather than the cooling failing.
// It is a statement about what the RUNNER does, and it belongs beside BurstOnly
// for the same reason that one does — the fact is the kind's, and a controller
// deciding it from a name would go stale the moment a runner changed.
//
// It is not the inverse of BurstOnly. host-health honours a duration and applies
// no load at all; memory-bw and gemm-sweep take measurements that end when the
// measurement ends; nccl, ib-write-bw, gpudirect-rdma and tcp-baseline are short
// fabric measurements, and fabric-soak is the one that iterates for hours.
//
// KindCustom answers FALSE, and an unrecognised kind with it. The whole point of
// custom is an image this project knows nothing about, and this answer would
// suppress a safety action on somebody else's behalf — which is a worse guess to
// get wrong than BurstOnly's. A site running a custom soak asserts the hold on
// the node itself instead.
func (k TestKind) DrivesSustainedLoad() bool {
	return sustainedLoadKinds[k]
}

// soakKinds are the kinds whose runner turns BURNIN_DURATION_SECONDS into a
// window it actually fills, which is the only thing segmenting a test
// (spec.soak) can be about. An ALLOWLIST, on purpose: the old rule refused the
// two burst-only kinds and let everything else through, so host-health,
// dcgm-diag, memory-bw, disk-io and the rest could be sliced into segments that
// each ran for seconds and each counted as a full window.
//
// It is narrower than sustainedLoadKinds. dcgm-diag and xpu-diag hold a load,
// but their length is fixed by a diagnostic level and not by the duration, so a
// segment of either is a whole diagnostic run rather than a window of one.
//
// ADD A NEW KIND HERE only when its runner fills a window of the length it is
// asked for; TestEveryKindDeclaresWhetherItSoaks fails until it is classified.
var soakKinds = map[TestKind]bool{
	KindThermalSoak:  true,
	KindGPUBurn:      true,
	KindPowerSwing:   true,
	KindClockProbe:   true,
	KindFabricSoak:   true,
	KindMemoryStress: true,
	KindCPUBench:     true,
	KindP2PLinkSoak:  true,
	// Reports elapsed_s, and every link and AER figure it prints is a delta
	// over its own window, so each segment is a window of the soak (#966).
	KindPCIeLinkSoak: true,
}

// CanSoak reports whether spec.soak may segment this kind.
//
// KindCustom answers true: the image is the author's, this project cannot know
// whether it fills a window, and refusing it would take segmenting away from
// every site-supplied soak. The implicit elapsedS floor the planner adds to
// every soak is what keeps that honest, because a custom runner that exits
// early fails it. An unrecognised kind answers false, as elsewhere in this file.
func (k TestKind) CanSoak() bool {
	return k == KindCustom || soakKinds[k]
}

// Comparison is the operator applied by a Threshold. Metric and value are both
// parsed as float64 and compared with NO TOLERANCE — there is no epsilon
// anywhere in this API, and that is what makes each operator right for exactly
// one kind of metric.
//
// GreaterThanOrEqual and LessThanOrEqual are how a MEASUREMENT is gated: a
// floor, a ceiling, or the two together for a band. Anything with a unit —
// bandwidth, temperature, latency, clocks, a percentage — belongs here.
//
// Equal and NotEqual are EXACT, and they exist for DIMENSIONLESS COUNTERS:
// eccErrors Equal 0, throttleEvents Equal 0, miscompares Equal 0. On a counter
// exactness is the whole point, because a tolerance around zero ECC errors is a
// tolerance for ECC errors.
//
// DO NOT use Equal or NotEqual on a continuous measurement.
// `sustainedClockPct Equal 83.22` asks an averaged sample to reproduce a decimal
// string exactly; it will not, so the gate fails on every healthy node forever
// and each failure is reported in the same shape as a hardware verdict. A metric
// whose name ends in a unit suffix (Gbps, GBs, MBs, Us, Ms, S, C, W, Pct, MHz,
// Tflops) is continuous by construction — gate it with GreaterThanOrEqual
// and/or LessThanOrEqual instead. pkg/verdict.ValidateThresholds reports this
// misuse at authoring time, before a run has condemned anything: the operator
// runs it against the pinned plan at run start and records what it found on the
// BurnInRun's ThresholdsSound condition.
// +kubebuilder:validation:Enum=GreaterThanOrEqual;LessThanOrEqual;Equal;NotEqual
type Comparison string

const (
	// GTE and LTE gate a measurement; use both to express a band.
	GTE Comparison = "GreaterThanOrEqual"
	LTE Comparison = "LessThanOrEqual"
	// EQ and NEQ are exact comparisons, for dimensionless counters only.
	EQ  Comparison = "Equal"
	NEQ Comparison = "NotEqual"
)

// Applicability says what a threshold means on hardware that cannot produce the
// metric at all. It is NOT a way to make a gate optional — see the two values.
// +kubebuilder:validation:Enum=Required;RequiredIfMeasurable
type Applicability string

const (
	// Required is the default and keeps the fail-closed behaviour this project
	// is built on: the metric must be reported, and it must satisfy the
	// comparison. A metric the runner did not emit is a FAILURE, and so is a
	// metric the runner declared unmeasurable — an unmeasured quantity has not
	// been shown to be within limits, and acceptance must not assume it is.
	Required Applicability = "Required"

	// RequiredIfMeasurable keeps every bit of the Required behaviour EXCEPT the
	// one case where the runner has EXPLICITLY declared, for this execution on
	// this hardware, that the metric cannot be measured (the `metric=n/a`
	// sentinel in the runner stdout contract — see pkg/runner). In that one
	// case the threshold is not evaluated, and the run reports it as
	// not-evaluated rather than as satisfied.
	//
	// Absence is NOT a declaration. A runner that simply omits the metric — it
	// crashed before emitting, its probe timed out, someone renamed a key —
	// still fails the threshold exactly as under Required. Only the runner,
	// having looked at the hardware, can relax this gate; a profile author
	// choosing this value cannot.
	//
	// The case it exists for: NVIDIA GB10 / DGX Spark exposes no ECC to NVML at
	// all (its unified LPDDR5X has on-die ECC only), so eccErrors and
	// remappedRows are unmeasurable there — while on an ECC-capable part the
	// same gate must still fail a GPU whose ECC was switched off or whose
	// counters have moved.
	RequiredIfMeasurable Applicability = "RequiredIfMeasurable"
)

// Threshold gates a named metric emitted by the runner's result parser.
//
// A threshold naming a metric the runner did not emit is a FAILURE, never a
// pass: a missing measurement must not silently satisfy acceptance.
//
// Choosing the comparison matters as much as choosing the number — see
// Comparison. In short: dimensional metrics (a name ending in a unit suffix)
// take GreaterThanOrEqual/LessThanOrEqual; dimensionless counters take Equal or
// NotEqual, which are exact.
type Threshold struct {
	// Metric is the canonical metric name to gate, as the runner's result
	// parser emits it — e.g. "busBandwidthGBs", "eccErrors", "latencyUs".
	// Names are lowerCamelCase and a dimensional metric ends in a unit suffix;
	// a name that breaks that grammar is dropped during parsing, so a threshold
	// naming one can never be satisfied.
	//
	// The pattern is the apiserver's half of that rule and it is deliberately
	// only the half a regex can express: lowerCamelCase, which is what
	// contract.ValidateMetricName checks first. The other half — that a name
	// this project OWNS declares the unit it is registered with — needs the
	// registry and is enforced at plan time, where a violation refuses the run
	// as a config Error rather than condemning a node.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[a-z][a-zA-Z0-9]*$`
	Metric string `json:"metric"`

	// +kubebuilder:validation:Required
	Comparison Comparison `json:"comparison"` // no doc comment on purpose: controller-gen prefers a field's over its type's, and the type doc is what belongs in the CRD

	// Value is the number the metric is compared against, parsed as float64.
	// It must be finite: "NaN" and "Inf" parse as numbers but express no bound,
	// and NaN in particular compares false against everything, which would turn
	// NotEqual into a gate that always passes.
	//
	// Under Equal/NotEqual the comparison is exact, so this should be a whole
	// number counted by a counter. Under GreaterThanOrEqual/LessThanOrEqual it
	// is a bound and any finite value is meaningful.
	//
	// The pattern admits exactly the finite decimal forms ("20", "10.8", "-3",
	// "1e9") and refuses the ones that parse as float64 without expressing a
	// bound ("NaN", "Inf", "+Inf"), along with the ones that do not parse at all
	// ("twenty"). Every one of those is a gate that fails on every node forever
	// and reports it in the shape of a hardware verdict, so the apiserver is the
	// right place to say no — while the author is still holding the file.
	//
	// Exactly one of Value and FromBaseline is set in a spec. A threshold
	// written with FromBaseline gets its Value when the plan is pinned, and
	// the pinned plan carries both, so the verdict never re-reads a baseline.
	// +kubebuilder:validation:Pattern=`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`
	// +optional
	Value string `json:"value,omitempty"`

	// FromBaseline derives Value from a per-model baseline at plan time
	// instead of from a hand-typed number. See BaselineRule.
	// +optional
	FromBaseline *BaselineRule `json:"fromBaseline,omitempty"`

	// Applicability decides what happens when the hardware cannot produce this
	// metric. Defaults to Required, which is today's fail-closed behaviour.
	// +kubebuilder:default=Required
	// +optional
	Applicability Applicability `json:"applicability,omitempty"`

	// Provenance says where Value came from when it was not measured on this
	// hardware. The only value is "predicted": a bound derived from the
	// hardware catalog for a part nobody has captured a baseline on yet (see
	// pkg/hwcatalog/predict). Empty means the author stands behind the number.
	//
	// It changes NOTHING about evaluation (a predicted gate fails closed like
	// any other) and everything about what a pass is worth: every applied gate
	// and violation carries it into the verdict, and a passing result that a
	// predicted gate helped decide is reported as "Passed (provisional
	// thresholds)". A predicted value is replaced by a measured one, never
	// tightened in place.
	// +kubebuilder:validation:Enum=predicted
	// +optional
	Provenance ThresholdProvenance `json:"provenance,omitempty"`
}

// ThresholdProvenance says where a threshold's value came from. See
// Threshold.Provenance. A named string, so an unrecognised value from a newer
// producer decodes rather than erroring (the open-world rule in verdictwords.go).
type ThresholdProvenance string

// ProvenancePredicted marks a value derived from catalog specifications rather
// than measured on the part it gates.
const ProvenancePredicted ThresholdProvenance = "predicted"

// DeepCopyInto is hand-written, and deliberately not generated.
//
// Threshold is embedded in CRD specs, so apimachinery's deepcopy contract
// applies to it — but pkg/contract is NOT a Kubernetes API package and must not
// become one to satisfy that. Marking it for controller-gen made the generator
// try to deepcopy Envelope's time.Time fields, which it cannot: it expects
// metav1.Time. That is the correct refusal, and the right answer is these six
// lines rather than reshaping a neutral package around a generator.
//
// Threshold was four string-typed fields, for which a shallow copy IS a deep
// copy. FromBaseline (#699) is the first reference-typed field, and it and its
// own Resolved pointer are copied below; api/v1alpha1's generated code will
// not catch a field added here and forgotten there, so add it here too.
func (in *Threshold) DeepCopyInto(out *Threshold) {
	*out = *in
	if in.FromBaseline != nil {
		fb := *in.FromBaseline
		if in.FromBaseline.Resolved != nil {
			r := *in.FromBaseline.Resolved
			fb.Resolved = &r
		}
		out.FromBaseline = &fb
	}
}

// BaselineRule derives a threshold's value from a per-model baseline
// (pkg/modelbaseline) when the plan is pinned (#699).
//
// The rule must agree with the threshold's comparison: GreaterThanOrEqual
// takes the LOW side of the distribution (a floor), LessThanOrEqual the HIGH
// side (a ceiling). Equal and NotEqual are refused, because a counter's gate is
// a fact ("zero"), not a measurement. Exactly one of Quantile, Sigma and
// RelativeTolerance is set:
//
//	quantile q            floor = Q(q), ceiling = Q(q), type-7 over the values
//	sigma k               floor = median - k*1.4826*MAD, ceiling = median + k*1.4826*MAD
//	relativeTolerance r   floor = median*(1-r), ceiling = median*(1+r)
//
// A floor is rounded DOWN and a ceiling UP to six significant figures, so the
// rounding never tightens a gate. A metric the baseline holds fewer than five
// values of is not enforceable, and the run is refused rather than gated on it.
//
// "Exactly one" is enforced when the plan is built, not by a CEL rule here:
// thresholds sit in lists nested inside lists (profile tests, variants), and
// the apiserver's cost estimate multiplies a per-item rule by every level's
// worst-case length. A threshold with neither value nor fromBaseline is
// refused at plan time as Malformed, before any node is touched.
type BaselineRule struct {
	// Baseline names the baseline: a BurnInBaseline in the run's namespace for
	// the operator, a library entry key for `burnin run --baseline-library`.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Baseline string `json:"baseline"`
	// Key is the baseline metric to read, "test/metric" as burnin compare
	// names it. Defaults to this execution's own test name and the threshold's
	// metric, with the variant suffix when it is a variant cell.
	// +optional
	Key string `json:"key,omitempty"`
	// Quantile is a fraction in (0,1).
	// +kubebuilder:validation:Pattern=`^0?\.[0-9]*[1-9][0-9]*$`
	// +optional
	Quantile string `json:"quantile,omitempty"`
	// Sigma is a positive multiple of the robust sigma, 1.4826*MAD.
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]*)?|\.[0-9]+)$`
	// +optional
	Sigma string `json:"sigma,omitempty"`
	// RelativeTolerance is a fraction of the median in [0,1).
	// +kubebuilder:validation:Pattern=`^0?\.[0-9]+$|^0$`
	// +optional
	RelativeTolerance string `json:"relativeTolerance,omitempty"`
	// Resolved is written by the planner, never by an author: which baseline
	// revision the value came from. A spec that sets it is refused.
	// +optional
	Resolved *ResolvedBaseline `json:"resolved,omitempty"`
}

// ResolvedBaseline records, in the pinned plan, exactly what a fromBaseline
// threshold was resolved against, so the verdict can be traced to a digest.
type ResolvedBaseline struct {
	Name          string `json:"name"`
	Key           string `json:"key"`
	MetricKey     string `json:"metricKey"`
	Revision      int32  `json:"revision"`
	ContentDigest string `json:"contentDigest"`
	InputDigest   string `json:"inputDigest"`
	// N is how many values the distribution held.
	N int32 `json:"n"`
}

// FleetGateSpec declares a fleet-relative outlier gate on a test (#699): at the
// end of the run, each node's value of Metric is judged against its peers of
// the same hardware model in the same run, by robust z-score. The rule,
// defaults and fail-closed behaviour are pkg/verdict.EvaluateFleet's. Numbers
// are decimal strings, as Threshold.Value is, because a CRD carries no float.
type FleetGateSpec struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[a-z][a-zA-Z0-9]*$`
	Metric string `json:"metric"`
	// Tail is the bad side: Low, High or Both.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=Low;High;Both
	Tail string `json:"tail"`
	// MaxRobustZ is the outlier bound in robust sigmas. Default 3.5.
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]*)?|\.[0-9]+)$`
	// +optional
	MaxRobustZ string `json:"maxRobustZ,omitempty"`
	// MinPeers is the least usable values a model group needs. Default 5.
	// +kubebuilder:validation:Minimum=3
	// +optional
	MinPeers int32 `json:"minPeers,omitempty"`
	// MinRelScale is the least scale, as a fraction of the median. Default 0.02.
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]*)?|\.[0-9]+)$`
	// +optional
	MinRelScale string `json:"minRelScale,omitempty"`
}

// DeepCopyInto is hand-written for the reason Threshold's is. All value fields.
func (in *FleetGateSpec) DeepCopyInto(out *FleetGateSpec) { *out = *in }

// DeepCopy returns a new FleetGateSpec with the same value.
func (in *FleetGateSpec) DeepCopy() *FleetGateSpec {
	if in == nil {
		return nil
	}
	out := new(FleetGateSpec)
	*out = *in
	return out
}

// DeepCopy returns a new Threshold with the same value.
func (in *Threshold) DeepCopy() *Threshold {
	if in == nil {
		return nil
	}
	out := new(Threshold)
	in.DeepCopyInto(out)
	return out
}

// AcceleratorVendors is the single source of truth for the vendor names this
// project has a NAME for, as opposed to a raw PCI hex ID it merely records.
// Vendor support is data, not code (docs/vendors/README.md) — adding one here
// is the whole change; nothing in internal/controller ever branches on a
// vendor name, so this list changing shape is not a controller change.
//
// Four sources are required to agree with this list, exactly, and each is
// checked against it by a test:
//   - api/v1alpha1.VendorImage's `+kubebuilder:validation:Enum` marker
//     (api/v1alpha1/burnintest_test.go) — the apiserver's own gate, checked
//     by scraping the marker text, since a kubebuilder marker is not Go code
//     a test can call.
//   - pkg/hostinfo's PCI-vendor-ID table (pkg/hostinfo/hostinfo_test.go).
//   - runners/fingerprint-probe's OWN COPY of that table
//     (runners/fingerprint-probe/pci_vendors_test.go) — a second
//     implementation forced by the image build (issue #250), which is why it
//     is checked from a _test.go file rather than importing this package
//     directly: a runner's non-test sources are standard-library-only.
//   - AcceleratorVendorDomains below, which is how NodeFingerprint names a
//     vendor from a label or resource domain (pkg/contract/vocabulary_test.go).
//
// Sorted, so a diff against any of the four sources is stable.
var AcceleratorVendors = []string{"amd", "habana", "intel", "nvidia", "tenstorrent"}

// AcceleratorVendorDomains maps the REGISTRABLE domain a device plugin
// publishes node labels and extended resources under to the vendor it names.
// internal/controller.vendorFromDomain reads the vendor through this table and
// nowhere else.
//
// It is an allowlist because the domain is chosen by whoever writes the label.
// Deriving the vendor from any domain's first label made `amd.io/gpu.count` an
// AMD accelerator and `nvidia.example/gpu.product` an NVIDIA one, and the
// vendor selects the runner image: a label writer could steer which image runs
// on a node. A domain not listed here still has its facts recorded, with the
// vendor "unknown", which resolves no vendor image. Adding a vendor is adding
// its domain here and its name above; a test holds the two to each other.
var AcceleratorVendorDomains = map[string]string{
	"amd.com":         "amd",
	"habana.ai":       "habana",
	"intel.com":       "intel",
	"nvidia.com":      "nvidia",
	"tenstorrent.com": "tenstorrent",
}

// ReservedEnv are the environment variables the contract itself owns. A
// BurnInTest's spec.runner.env (and a variant's own env, which replaces it)
// must never be able to set one of these — BURNIN_ROLE decides which end of a
// link a runner is, and a profile that could set it could make both ends the
// client; BURNIN_RESOURCE_LIMITS is what a multi-device runner trusts to tell
// allocated devices from merely visible ones, and a profile that could set it
// could tell a runner it owns a board it was never handed
// (docs/dev/multi-device.md).
//
// Exported here, rather than kept as pkg/localrun's own private copy, because
// both dispatchers must refuse the SAME profiles: pkg/localrun already
// refused these (silently dropping the override, favouring the contract's own
// value), but the operator did not, so a profile illegal on bare metal was
// legal in-cluster (#404) — the exact divergence pkg/localrun's own
// "mirrors podForTest" comment exists to prevent.
var ReservedEnv = map[string]struct{}{
	"BURNIN_DURATION_SECONDS": {},
	"BURNIN_ATTEMPT":          {},
	"BURNIN_ROLE":             {},
	"BURNIN_PEER_HOST":        {},
	"BURNIN_PEER_NODE":        {},
	"BURNIN_RANK":             {},
	"BURNIN_NRANKS":           {},
	"BURNIN_ROOT_HOST":        {},
	"BURNIN_ROOT_NODE":        {},
	"BURNIN_RESOURCE_LIMITS":  {},
	EnvResourceClaims:         {},
	// The run-scoped fault watch (#717). A profile that could set these on an
	// ordinary test would turn a 15-second host-health sample into a watcher
	// that never exits, killed at its deadline and recorded as an Error.
	"BURNIN_FAULT_WATCH":       {},
	"BURNIN_FAULT_WATCH_SINCE": {},
	EnvExpectedAccelerators:    {},

	// The redfish-oob contract (#680). The operator renders these from
	// spec.redfish, and the credentials only ever from a Secret that carries
	// the bmc-credential label; a profile that could set them through
	// spec.runner.env would bypass that opt-in.
	"BURNIN_REDFISH_ENDPOINT":     {},
	"BURNIN_REDFISH_USERNAME":     {},
	"BURNIN_REDFISH_PASSWORD":     {},
	"BURNIN_REDFISH_CA_BUNDLE":    {},
	"BURNIN_REDFISH_POLL_SECONDS": {},

	// The node-cycle contract (#764). Rendered from spec.cycle and from the
	// Node object; a profile that could set them through spec.runner.env could
	// point a link flap at the management interface the operator vetted away.
	"BURNIN_CYCLE_ACTION":               {},
	"BURNIN_CYCLE_COUNT":                {},
	"BURNIN_CYCLE_RESET_TYPE":           {},
	"BURNIN_CYCLE_INTERFACE":            {},
	"BURNIN_CYCLE_PROTECTED_IPS":        {},
	"BURNIN_CYCLE_HOLD_DOWN_SECONDS":    {},
	"BURNIN_CYCLE_LINK_TIMEOUT_SECONDS": {},
	"BURNIN_RUN_NODE_COUNT":             {},
}

// EnvExpectedAccelerators is how many accelerators the operator knows the node
// carries (from its NodeFingerprint). A device runner that sees none, or fewer,
// reports a Fail with ExpectedHardwareAbsent rather than a Skip: a node whose
// driver injection broke or whose GPUs left the bus is not "not applicable".
// Absent means unknown, and the runner behaves as it always did.
const EnvExpectedAccelerators = "BURNIN_EXPECTED_ACCELERATORS"

// EnvResourceClaims carries what a pod's Dynamic Resource Allocation claims
// (spec.resourceClaims, #675) request, per DeviceClass, as
// "class=count[,class=count]" sorted by class: "gpu.nvidia.com=4,
// compute-domain-default-channel.nvidia.com=1". A count is a whole number, "all"
// for a request in allocationMode All (every matching device on the node), or
// "?" where the operator could not establish one (a prioritized-list request
// whose alternatives differ, or one that shares a device's capacity). It is
// the DRA half of BURNIN_RESOURCE_LIMITS: the operator interprets no class, and
// a runner adds its own vendor's accelerator classes to its budget
// (runners/common/device_fold.h). Absent when the pod has no claims.
const EnvResourceClaims = "BURNIN_RESOURCE_CLAIMS"

// EnvRunNodeCount names the variable carrying how many nodes the run selected
// for a test: the whole target list in a cluster (at every scope), this host
// alone on bare metal unless a Pair or Group rendezvous says otherwise. A
// runner may use it to explain itself — "only one node in scope" — but must
// never treat its absence as a statement about the run, and no verdict may
// depend on it (see docs/runner-contract.md).
const EnvRunNodeCount = "BURNIN_RUN_NODE_COUNT"
