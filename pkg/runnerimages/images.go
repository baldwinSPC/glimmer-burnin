// Package runnerimages is the one place that says which image implements which
// TestKind.
//
// It lives here rather than in internal/controller because the operator is not
// the only thing that runs these images. GEP-0178's design is one brain and two
// dispatchers: a bare-metal path runs the same runners on a host that is not a
// cluster member, and if it kept its own copy of this table the two would drift.
// The drift would be invisible until a node passed under one dispatcher and
// failed under the other — and this solution already has one instance of that
// exact failure on record, a second implementation running a DIFFERENT test
// under the same TestKind name.
//
// So the table is public, both dispatchers read it, and a release that repins
// every image edits one file.
package runnerimages

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// image is a default runner image and the vendor's hardware it can measure.
//
// The vendor distinguishes accelerator-specific defaults from runners that
// measure host resources and can be used on any node.
type image struct {
	Ref string
	// Vendor is VendorAny where the image measures no accelerator and therefore
	// runs on any node. Never empty; TestEveryDefaultDeclaresItsVendor refuses
	// that, because an undeclared vendor would silently read as "serves
	// everything" — the fail-open this column exists to close.
	Vendor string
}

// Vendor names, matching NodeFingerprint's own vocabulary, which is derived from
// the DNS domain of the label or resource that published the fact. They are
// LOOKUP KEYS: nothing in this package or in internal/controller branches on
// their values.
const (
	VendorNVIDIA = "nvidia"
	// VendorAny marks an image that measures no accelerator and so runs
	// anywhere. Deliberately a character no DNS domain can produce, so it can
	// never collide with a real vendor name.
	VendorAny = "*"
)

// defaults maps a TestKind to its default runner image. A kind
// without an entry requires spec.runner.image — scheduling a pod with no image
// would produce an ImagePullBackOff blamed on the hardware.
//
// Images are pinned by version, never :latest: a readiness/acceptance verdict
// must be reproducible, and a floating tag changes the test under every
// existing profile with no audit trail.
//
// PUBLICATION STATUS — every entry below is published, public, and immutable.
//
// One image is v0.6.2, three are v0.6.4, three are v0.7.0 and five are
// v0.7.1, all published to GHCR, public, and anonymously pullable. The spread
// is not drift: see the numbered reasons on the table below, which is where
// it is decided.
//
// thermal-soak and gpu-burn moved to v0.7.1 for #441: the Xid watch
// (docs/dev/multi-device.md's soak family, wired up in an earlier release)
// was tracked correctly but never reached the printed report — every
// xidEvents/xidWindowsWatched gate, including the flagship
// config/samples/segmented-soak.yaml worked example, Failed on every node
// regardless of hardware health. Hardware-verified on this fleet: xidSource
// went from "none" with no diagnostic to "kmsg" with a correct count. The
// ROCm siblings subsequently shipped separately at v0.1.0 (vendorDefaults).
//
// dcgm-diag, host-health and memory-bw joined them at v0.7.1 for a different
// reason, found by #379's own guard (hack/checkpins) the moment it existed:
// all three were pinned to an image built before a metric rename
// (gpu_count -> devices_visible, part of the multi-device conversion's naming
// migration) that had already landed in their source. Hardware-verified on
// this fleet: devicesVisible=1, all three pass. #447 tracked the finding;
// this closes three of its four rows — nccl's drift is a real added
// capability (Node-scope collective support), not a rename, and needs its
// own verification pass rather than a same-batch republish.
//
// EVERY ONE OF THESE HAS NOW RUN ON REAL SILICON. That sentence was not true
// until 2026-08-17, and the list of exceptions this comment used to carry is
// gone rather than shortened. A full-fleet pass on a two-node DGX Spark (GB10,
// CC 12.1, driver 580.82.09, operator v0.6.3) executed all sixteen built-in
// kinds. What each runner actually established:
//
//	compute-smoke   FP4_GEMM_PASS, 104 TFLOPS — the sm_121a path executed and
//	                got the right answer, which is its one claim
//	gemm-sweep      all five precisions, both nodes, 10 cells green
//	host-health     passed both nodes, with #377's nicCount fix in the build
//	clockprobe      passed both nodes
//	memory-bw       passed both nodes
//	memory-stress   passed both nodes
//	disk-io         passed both nodes
//	dcgm-diag       DCGM_DIAG_PASS with 3 of 3 subtests RUN — reached only with
//	                persistence mode enabled AND #364's BURNIN_DCGM_ALLOW
//	                clearing the per-SKU gate. Three distinct verdict paths were
//	                observed in sequence: unjudged-on-config, partly-checked, pass
//	ib-write-bw     99.63 Gbps, 1.58 us avg, p99 2.02 us
//	nccl            Pair 11.63 GB/s; GROUP 11.97 GB/s over 2 ranks
//	gpudirect-rdma  correctly SKIPPED — GB10 exposes no peer-memory provider,
//	                so a skip is the right answer and a pass would be a lie
//	fingerprint-probe  FAILED, and the runner is wrong rather than the part: a
//	                GB10 enumerates as PCI class 0x030000 (VGA), which pci.go
//	                deliberately excludes, so it reports acceleratorCount=0 on a
//	                node compute-smoke measured at 104 TFLOPS. See #380.
//	thermal-soak,
//	gpu-burn        SIGKILLed mid-window — see the #280 note below
//
// THE N-RANK PATH HAS NOW EXECUTED. This comment used to say no collective had
// ever run through Group scope on any hardware. One has, at two ranks. THREE
// ranks remains untested, and two nodes cannot test it.
//
// The fabric three (ib-write-bw, nccl, gpudirect-rdma) were held back from
// v0.6.2 and v0.6.3 precisely because nobody had watched them carry traffic.
// They now have, so they move together at v0.6.4 — but note WHAT the pass
// required: hostNetwork AND privileged, neither of which the shipped Pair
// sample sets. Without both, route-based device selection cannot work inside a
// pod netns and uverbs cannot be opened at all. That is #381, and until it is
// fixed a user following the sample gets an Error that reads like a bad link.
//
// One measured caveat that belongs with these tags rather than in a release
// note, because it decides how a soak is scheduled: on this fleet a
// thermal-soak pod is SIGKILLed after 45-106 s IN KUBERNETES while the identical
// image runs its full window under the bare-metal CLI on the same GPU. That is
// not thermal — it was reproduced from a 53 C start, dying at 68 C — and it is
// unresolved (issue #280). Re-measured 2026-08-17 with a NEW fact: gpu-burn
// completed its full 300 s window on spark-85a9 and was killed at 60 s on
// spark-043a in the SAME run, so the kill is not universal and not a property
// of the image or the duration. A long soak scheduled through the operator on a
// GB10 still will not reliably complete.
//
// FIVE MORE MOVED TO v0.7.0 for the multi-device conversion
// (docs/dev/multi-device.md): clockprobe, compute-smoke, gpu-burn,
// thermal-soak and gemm-sweep now iterate every device the pod was allocated
// instead of device 0 alone, rather than measuring device 0 and calling it
// the node. Verified on the same two-node GB10 fleet: deviceCount and
// devicesVisible correctly report 1, the soak family's deviceConcurrency=all
// default and the measurement kinds' sequential default both behaved as
// designed, fingerprint-probe's #380 fix held, and gemm-sweep passed all five
// precision cells on both nodes. Still single-device qualification only — the
// fleet has one GPU per node, so N>1 device folding itself remains unverified
// on real hardware (#402). See README's "Qualified on hardware" section for
// the fuller writeup.
//
// The v0.3.0 tags remain published and immutable, and the measurements behind
// THEM were taken on a two-node DGX Spark cluster with the v0.2.0 build of the
// same sources: the Node-scope suite passed 10/10 across both nodes, and the
// Pair-scope fabric suite passed with ib-write-bw at 99.61 Gb/s, nccl at
// 12.02 GB/s bus bandwidth, and gpudirect-rdma correctly reporting exit 2 on
// hardware whose unified memory has no peer-memory provider. Pin v0.3.0 if
// hardware-verified images matter more to you than the v0.4.0 fixes — but read
// the release notes first: two of those fixes are false negatives that were
// certifying hardware nobody measured.
//
// RTX PRO 6000 Blackwell Server Edition (10de:2bb5, CC 12.0, amd64): one
// 4-GPU node ran every published CUDA runner at v0.11.1-unverified, NOT the
// pins below, on driver 595.112.07 (CUDA 13.2), kernel 6.8.0-151-generic,
// Ubuntu 24.04.5, NVIDIA Container Toolkit 1.20.2 and no DCGM (dcgm-diag did
// not run). Digests: testdata/hardware/rtx-pro-6000/images.lock; host
// versions: host-versions.txt beside it; measured profile:
// config/samples/measured-rtx-pro-6000.yaml. A pin moves only after a
// verified publish is re-run there, since a verified publish rebuilds.
//
// ARCHITECTURE: linux/amd64 AND linux/arm64. A node pulls only its own
// platform's layers, so one tag serves an x86 rack and a Grace rack alike, and
// x86 users no longer need to set spec.runner.image to run at all.
//
// That is the HOST axis and it is not the GPU axis. A tag resolving on a host
// says nothing about whether the image contains code for the accelerator in it —
// compute-smoke carries only the CC 12.x kernel and reports a B200 as an ERROR,
// hardware unjudged — not a Skip, because a B200 does do NVFP4 and the test
// applies to it — and nccl ships one gencode that an unlisted fleet must
// rebuild. Each runner's README states its
// GPU coverage; conflating the two is how an operator ends up reporting Error on
// hardware it simply was not built for.
//
// A missing entry fails fast and legibly at plan time ("set spec.runner.image");
// a present-but-unpullable entry fails slowly, per node, and looks like an
// infrastructure fault rather than a configuration one. That asymmetry is why
// nothing is listed here before it is actually published.
//
// The names follow the publish workflow's own construction —
// ghcr.io/<owner lowercased>/glimmer-burnin-<kind>:<version> — so an entry here
// and a workflow_dispatch of publish-runner with the same version agree by
// construction rather than by anyone remembering to keep them in step.
var defaults = map[contract.TestKind]image{
	// compute-smoke moves off v0.1.0 deliberately. That tag is public and
	// immutable and stays exactly as it is, but it reports "no usable CUDA
	// device", a wrong-arch image, and every CUDA runtime error as exit 1 —
	// a hardware FAILURE verdict against the node. v0.2.0 was the first build
	// where those are exit 3, Error, hardware unjudged. Anyone still pinning
	// v0.1.0 keeps the old behaviour, which is why those are new tags and not
	// repushed ones. Moved again to v0.7.0 with the rest of the multi-device
	// batch — see the header comment above.
	contract.KindComputeSmoke: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.7.0@sha256:59d711cf4dcc04d4fbd3daddf43eae8e0ff7c1daa28bbe787dffb7cb4e97f1a0", Vendor: VendorNVIDIA},

	// This table is deliberately MIXED, and the reasons are different.
	//
	// (1) TWO runners are at v0.6.4 because their source has not moved since
	// tonight's full-fleet pass cleared their hardware gate: ib-write-bw and
	// gpudirect-rdma, which had been held at v0.6.0 since #363 with nothing
	// having watched them carry traffic. They have now — 99.63 Gbps and a
	// correct Skip respectively. nccl was a third member of that pass (11.63
	// GB/s Pair, 11.97 GB/s Group) but its SOURCE has since moved twice over
	// (Node-scope collective support, then Group rendezvous) and it is pinned
	// separately below, at v0.7.0, once a fresh build was verified (#447).
	//
	// (2) memory-stress is at v0.6.2 because its source has not moved since that
	// image was built. Republishing an unchanged runner spends fleet-wide risk
	// to change nothing.
	//
	// (3) The C++/CUDA runners at v0.6.x stay there because they contain NO Go
	// binary at all. There is no stdlib in them to patch. Every published v0.6.0
	// GO image was built on go1.24.13, an end-of-life branch none of the
	// advisories were fixed on, measuring 29 reachable vulnerabilities (#309) —
	// which is why every Go runner here has moved off it.
	//
	// (4) clockprobe is at v0.7.0 with the rest of the multi-device batch (see
	// the header comment above) even though it too contains no Go binary — it
	// moved because its SOURCE changed (device iteration,
	// docs/dev/multi-device.md), not for a stdlib patch. thermal-soak, gpu-burn,
	// host-health and memory-bw moved AGAIN, to v0.7.1, for the same class of
	// reason: #441's Xid-watch fix and #447's devicesVisible rename, both source
	// changes with no Go binary involved for the C++/CUDA ones among them.
	// dcgm-diag moved a further step, to v0.7.2, once #371's excused-NotRun fix
	// (the OUTRIGHT-SKIPPED-subtests message) landed after v0.7.1 was already
	// cut — verified against real gated plugins on spark-85a9 before publishing.
	//
	// A pin equal to the newest tag is NOT the same claim as a pin whose image
	// was built from the source in this tree, and only the second means anything
	// to a node that pulls it. Both drifted within one day (#374, and again
	// here), each caught by hand while doing something else. #379 is the guard
	// that should be doing the catching, and now does.
	//
	// nccl's own drift (#447) is the largest yet caught by that guard: ~1400
	// lines across collective.h, main.go, nccl_pair.cu and its tests, published
	// as v0.7.0 and re-verified fresh (Node-scope single-GPU skip path, exit 2
	// with the NCCL_SKIP marker) before pinning, since a locally-built image
	// having been verified once before is not the same claim as the tag a node
	// actually pulls having been.
	// nccl moves to v0.9.0 (#507), and this one was not merely stale — it was
	// WRONG in a way the others are not. v0.7.0 predates #501's multi-rail
	// selector, so on a fleet with two collective rails it pins one and reports
	// roughly half the bandwidth the hardware has. That is not a degraded
	// measurement, it is a measurement of a different topology, and
	// config/samples/pair-network-acceptance.yaml's 19.913 floor — derived from
	// the collective's summed per-rail PCIe budgets — CANNOT be met by it. The
	// shipped sample could not pass with the shipped default image.
	//
	// A minor bump rather than a patch, because the pin changes what the runner
	// MEASURES: ~12 GB/s single-rail becomes 22.50 +/- 0.234 (n=10) on this
	// fleet, so any threshold calibrated against v0.7.0 means something
	// different against v0.9.0. Anyone carrying their own nccl floor has to
	// re-derive it, and a patch version would not say so.
	//
	// Verified before publishing, per the rule above that a locally-built image
	// verified once is not the same claim as the tag a node pulls: 10 Pair runs
	// with the selector confirmed firing in the client log ("pinning NCCL to 2
	// rails"), and a confirming run of the shipped sample settling Passed at
	// 22.83 GB/s against its real floor.
	//
	// #509 found eight pins stale at once — tcp-baseline, host-health,
	// ib-write-bw, clockprobe, dcgm-diag, memory-bw, gpu-burn and
	// thermal-soak — none of it comment drift (memory-bw is 600 lines), and
	// none republished in that PR: publishing a runner image without
	// verifying its kernel on real hardware is the one thing this file's own
	// history says never to do, and eight verifications is not one session's
	// work. #479 tracks the six of those still open (clockprobe, dcgm-diag,
	// host-health, memory-bw, thermal-soak, gpu-burn as re-found by a later
	// checkpins run); tcp-baseline and ib-write-bw's #509 staleness closed
	// separately. tcp-baseline has since gone stale again for an unrelated
	// reason — #482's accept-then-classify redesign — landed and hardware
	// verified 2026-08-29 but not yet republished.
	//
	// clockprobe moves to v0.7.1 (#479), closing its row. Purely additive:
	// two new Evidence metrics, memClockPct and its ratedMemClockMHz
	// denominator (#301) — the memory-domain analog of sustainedClockPct,
	// landed thresholdless because nobody has yet watched a wedged part's
	// memory clock move. No existing metric, verdict, or behavior changed,
	// so this is a patch. Hardware-verified on spark-043a: CLOCKPROBE_PASS,
	// every pre-existing metric unchanged from its v0.7.0 baseline, and the
	// new pair correctly OMITTED rather than fabricated — GB10's NVML
	// refuses NVML_CLOCK_MEM entirely (nvml_unsupported names both
	// ratedMemClock and memClock), so this SKU can never populate them, and
	// the runner says so instead of guessing.
	contract.KindClockProbe: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-clockprobe:v0.7.1@sha256:529123d96817668db11b91fa403affb3d59909e4fce17e4dc6720058de9aa03b", Vendor: VendorNVIDIA},
	// dcgm-diag moves to v0.7.3 (#479, #370), closing its row. A patch: the
	// only .go source change since v0.7.2 is a new pre-flight refusal in
	// loadConfig — enabling a plugin past DCGM's default per-SKU allowlist
	// without an explicit, sufficiently long BURNIN_DURATION_SECONDS now
	// errors before any DCGM invocation, rather than silently truncating a
	// run against a level-derived timeout known to be wrong (memory alone
	// measured 282-301s on this fleet's GB10, a spread no level-derived
	// budget can safely predict). It does not touch what a correctly
	// configured run measures — only adds a guard against a specific
	// misconfiguration — so nothing calibrated against v0.7.2 changes
	// meaning here.
	//
	// Hardware-verified on spark-043a, against the actual publish-candidate
	// image: a gated plugin with an insufficient duration refuses
	// immediately with the new #370 message; the default (no gated plugin)
	// path proceeds past this check exactly as before, unaffected — it
	// fails later for the expected, unrelated reason (spark-043a carries no
	// DCGM installation at all; DCGM on this fleet is 85a9-only).
	contract.KindDCGMDiag: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-dcgm-diag:v0.7.3@sha256:485f48db91ab5f89ba442ef2f001236f23e6be8835b5e592510835a8543ddd22", Vendor: VendorNVIDIA},
	// host-health moves to v0.7.2 (#479), closing its row — and it is worth
	// recording that this one is a NO-OP republish. hack/checkpins flags the
	// runner's directory as changed, and it is: #488 widened a unit test's
	// heap-retention tolerance from a fifth to a third (CI-runner GC noise
	// was tripping it, not real retention), and #302 corrected README
	// guidance about which kmsg-access recipe actually works. Neither
	// touches a .go source file the binary is built from — only
	// kernlog_test.go and README.md changed — so the compiled artifact is
	// unchanged from v0.7.1. Republished anyway to close the stale-pin flag
	// and keep this table's own claim ("every pin traceable to a verified
	// build") true. Confirmed on spark-043a: HOST_HEALTH_OK, and the
	// xid_source=none detail text matches #134/#302's documented recipe
	// exactly for the (deliberately unprivileged) way this smoke test was
	// invoked — not a regression, the same behavior v0.7.1 already had.
	contract.KindHostHealth: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.7.2@sha256:af520609105f1200bb3a80996d8029c19d0eac748f753e52b2fef2b4bc2d3df6", Vendor: VendorNVIDIA},
	// memory-bw moves to v0.8.0 (#479, #431), closing its row. A minor bump,
	// not a patch: device_fold.h (553 new lines) adds real multi-device
	// folding — a board with more than one GPU is now measured and gated on
	// its WORST device rather than device 0 alone, which is a genuine
	// measurement-semantics change wherever it applies, even though this
	// fleet's single-GPU boards see identical numbers before and after.
	//
	// Hardware-verified on spark-043a, against the actual publish-candidate
	// image (built fresh from this source, not inferred from #431's own
	// investigation): a correct budget (BURNIN_RESOURCE_LIMITS naming the 1
	// GPU actually visible) passes exactly as before —
	// hostToDeviceBandwidthMaxGBs 58.72-58.73, deviceToHostBandwidthMaxGBs
	// 59.08-59.34, deviceToDeviceBandwidthMaxGBs 121.49-121.76 across three
	// runs. A WRONG budget (claiming 2 GPUs the runtime shows only 1 of)
	// correctly refuses rather than folding a partial board:
	// "this pod was allocated 2 device(s) but the runtime shows 1 [...] a
	// fold over a partial board would certify devices nobody measured" —
	// the new safety behavior #431 exists for, confirmed firing on the
	// actual image being pinned.
	contract.KindMemoryBW:     {Ref: "ghcr.io/baldwinspc/glimmer-burnin-memory-bw:v0.8.0@sha256:50a61ace77dbb2f8db7837e284a5a29016c77e6bae4edf063cd411667a468e01", Vendor: VendorNVIDIA},
	contract.KindMemoryStress: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-memory-stress:v0.6.2@sha256:0a48bb88900802fb65a041b77b8eaf8122368de67d0d2fe9565f252c778fd38f", Vendor: VendorAny},
	// thermal-soak and gpu-burn move to v0.7.2 together (#479, #166), closing
	// both rows — they share soak_core.cuh, so #166's power-swing addition
	// (a new TestKind, DutyCycle bookkeeping and its swing_* evidence keys)
	// landed in both at once. A patch for both: DutyCycle is an ADDITIVE
	// trailing parameter defaulting to nullptr, and neither call site here
	// ever passes one, so every touch point the diff adds — takeSample's
	// duty fields, buildDeviceReport's swing_* keys, emitMeasurement's
	// dutyCycleKnown guard — is provably inert for these two kinds by
	// construction, not just by convention. power-swing itself is a
	// separate, not-yet-published TestKind; it needs its own verification
	// and pin when it ships.
	//
	// Hardware-verified on spark-043a, against the actual publish-candidate
	// images: THERMAL_SOAK_PASS and GPU_BURN_PASS, sustained_clock_pct in
	// the same healthy 79-81% band this fleet has shown all night, and —
	// the direct test of the additive claim — zero swing_* keys anywhere in
	// either runner's output, confirming DutyCycle's absence really does
	// keep power-swing's bookkeeping out of both reports.
	contract.KindThermalSoak: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-thermal-soak:v0.7.2@sha256:bf850702ed991468024461ccdfc555497419b68293e82d50095c141af51a80e2", Vendor: VendorNVIDIA},
	contract.KindGPUBurn:     {Ref: "ghcr.io/baldwinspc/glimmer-burnin-gpu-burn:v0.7.2@sha256:7dbd8cf7e03d682f11ea325ec63b28578bc9a66857c1c382063d9a9e40c49691", Vendor: VendorNVIDIA},
	// ib-write-bw moves to v0.6.5, a no-op republish surfaced by `checkpins`
	// rather than by #479: fabric_contract_test.go — the drift guard for
	// scaffolding shared across the fabric runners — picked up documentation
	// and table entries from #499 (fabric-soak joining the shared-source
	// guard) and #489/#501 (nccl's deliberate rail-selection fork), and both
	// landed after v0.6.4 was built. `git diff` against the pinned commit
	// shows exactly one file touched in this directory, and it is that test
	// file — zero non-test .go changes, so the compiled binary is byte-for-
	// byte what v0.6.4 already shipped.
	//
	// Republished anyway to close the stale-pin flag, and confirmed on
	// spark-85a9 against the actual publish-candidate image: the server
	// discovered all four RDMA ports (roceP2p1s0f0/f1, rocep1s0f0/f1) exactly
	// as before, RLIMIT_MEMLOCK handling was unchanged, and the readinessProbe
	// port (:18510) bound and waited for a peer — the same known-good v0.6.4
	// behavior, on the actual bits being pinned.
	contract.KindIBWriteBW: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-ib-write-bw:v0.6.5@sha256:adb0844a5508bcff5b5aabb8a3a277b4c35f7f1e9904e04d6852dda1b07b5910", Vendor: VendorAny},
	// nccl moves to v0.9.1 (#517, #518). A patch, not a minor bump: unlike
	// v0.7.0 -> v0.9.0, this does not change what a healthy collective
	// measures — every run tonight landed in the same ~19.5-19.7 GB/s band
	// v0.9.0 already reported. It fixes two dispatcher-only defects with no
	// Kubernetes exposure: bare-metal Group scope's root rank could not
	// start a collective at all (groupRendezvous refused an empty
	// BURNIN_ROOT_HOST for rank 0, which serves the bootstrap handle rather
	// than fetching one — the operator never hits this, since it always
	// hands rank 0 a self-referencing DNS name), and a stderr log line that
	// leaked into Kubernetes-harvested envelopes as a stray, unregistered
	// rlimitMemlock metric (bare-metal keeps stdout/stderr separate and
	// never saw it).
	//
	// Verified before publishing: the naive form of the rank-0 fix (loosen
	// the validation alone) reproduced a hang 2/2 times on real hardware —
	// resolveHostWithin("", 2m) cannot tell a permanently-empty host from a
	// Kubernetes DNS name not yet published, and burns its whole budget on
	// either, leaving no deadline left to run the collective. The corrected
	// fix (skip the resolve attempt when there is nothing to resolve) passed
	// 2/2, fast, on both Sparks.
	contract.KindNCCL:      {Ref: "ghcr.io/baldwinspc/glimmer-burnin-nccl:v0.9.1@sha256:80bd16bdd31c4122db18107d993d5270681e0f712fcb622a70a53c3d6a14c178", Vendor: VendorNVIDIA},
	contract.KindGPUDirect: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-gpudirect-rdma:v0.6.4@sha256:f21b7bb48c7c10f21a37bd25177f24fbe9264931b4af0e7f48ec0b536ae28a50", Vendor: VendorNVIDIA},

	// tcp-baseline moves to v0.1.2 (#482): the original design required the
	// SERVER to set TCP_BASELINE_INTERFACE, which is structurally impossible
	// to satisfy honestly — a Pair-scope server starts before the client pod
	// or its DNS name exist, so there is nothing for the server to resolve
	// its peer against. Worse, the old readinessProbe targeted iperf3's own
	// port, which only opens after a handshake that itself depends on the
	// client existing — and the operator refuses to create the client until
	// the server probe succeeds, a structural deadlock rather than a bug in
	// either side. The fix adds a dedicated guard port (5202) that listens
	// immediately at startup and satisfies readinessProbe on its own; once
	// the client actually connects, the server classifies its peer from the
	// accepted socket's local/remote address (accept-then-classify) instead
	// of pre-resolving it, and only then starts iperf3.
	//
	// Verified in two rounds. First, earlier tonight, a full two-Spark Pair
	// test through the operator (not a standalone container): the guard port
	// satisfied readinessProbe immediately with no deadlock, the client
	// connected and the run measured 49.68 Gbps / 0 retransmits / 290us mean
	// RTT, and tcpTestInterface=enP2p1s0f1np1 was discovered correctly with
	// no TCP_BASELINE_INTERFACE override set anywhere. Second, a fresh
	// confirming run directly against this exact publish-candidate image on
	// spark-043a: the server bound its guard port and waited patiently for a
	// peer rather than refusing or crashing. Needs no accelerator, so
	// VendorAny like ib-write-bw.
	contract.KindTCPBaseline: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-tcp-baseline:v0.1.2@sha256:a4252a9d79b9a0159453000fd2b2721d35f47eda6ecfa1f6249602be4fcea32a", Vendor: VendorAny},

	// disk-io joined the table at v0.1.0 (#242), verified on a real Samsung
	// MZALC4T0HBL1 NVMe over ext4. The check that matters — does O_DIRECT
	// actually bypass the page cache — was proven definitively: two O_DIRECT
	// reads stayed in the 7.1-8.7 GB/s range, then an immediately-following
	// BUFFERED read of the SAME file (page cache genuinely cold, since
	// O_DIRECT never touched it) measured only 1.1 GB/s before a second
	// buffered read jumped to 7.1 GB/s once the cache warmed — the textbook
	// cache-bypass signature. Needs no accelerator, so VendorAny.
	contract.KindDiskIO: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-disk-io:v0.1.2@sha256:6722d20568c77e4b035733d913421553500b87780a9075a11358c3fb065b3501", Vendor: VendorAny},

	// gemm-sweep joined the table at v0.6.4 because its gate was met twice over:
	// the five captures #265 took, and a run through the OPERATOR on 2026-08-17
	// where all five precisions passed on both nodes as variant cells. Moved to
	// v0.7.0 with the rest of the multi-device batch — see the header comment
	// above.
	contract.KindGemmSweep: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-gemm-sweep:v0.7.0@sha256:2fc0c19782d7c7da99848da5ea6bea434fe63a52276d259a231c01c17066d151", Vendor: VendorNVIDIA},

	// KindCustom has no default by definition: it exists so a user can point
	// any image at the contract, and inventing a default would defeat it.
}

// Published ROCm siblings for linux/amd64. The image labels identify
// 368e986, which records the five runner measurements on gfx1151. Each
// is pinned to the index digest recorded when it was published (#531).
// RCCL has its own build and no public pin here.
var vendorDefaults = map[string]map[contract.TestKind]string{
	"amd": {
		contract.KindComputeSmoke: "ghcr.io/baldwinspc/glimmer-burnin-compute-smoke-rocm:v0.1.0@sha256:d95500204bc07be5bc374e31e728d623098377a80611582f3141500ba0550ddb",
		contract.KindClockProbe:   "ghcr.io/baldwinspc/glimmer-burnin-clockprobe-rocm:v0.1.0@sha256:4f761140c54eba8f5219fadbc4cd5599ac088abe4c3c30a2ab0fd797d2ee50f6",
		contract.KindMemoryBW:     "ghcr.io/baldwinspc/glimmer-burnin-memory-bw-rocm:v0.1.0@sha256:0721476e8f1e25b1727e2e61ed48cf82abe6c55b005f8e991971f81970d35352",
		contract.KindGPUBurn:      "ghcr.io/baldwinspc/glimmer-burnin-gpu-burn-rocm:v0.1.0@sha256:f5b4e064501ec1760638dd2b4529ffb0191548a4c044f3e5fa31c7281ae4db21",
		contract.KindThermalSoak:  "ghcr.io/baldwinspc/glimmer-burnin-thermal-soak-rocm:v0.1.0@sha256:6849b2566cb70eaeb734774c4c0414172e56030add4cc9ccabd82ea8fdaedeae",
	},
}

// PublishedRunners maps build directory names to all pinned image references.
func PublishedRunners() map[string]string {
	refs := make(map[string]string)
	for kind, img := range defaults {
		refs[string(kind)] = img.Ref
	}
	for _, images := range vendorDefaults {
		for _, ref := range images {
			name := strings.TrimPrefix(ref, "ghcr.io/baldwinspc/glimmer-burnin-")
			dir, _, _ := strings.Cut(name, ":")
			refs[dir] = ref
		}
	}
	return refs
}

// Default returns the image that implements a kind, and whether one exists.
//
// The bool is the whole interface. A kind with no default is not an oversight:
// it fails fast and legibly at plan time asking for spec.runner.image, which is
// far better than scheduling a pod with no image and getting an
// ImagePullBackOff that reads as a hardware fault.
func Default(kind contract.TestKind) (string, bool) {
	e, ok := defaults[kind]
	return e.Ref, ok
}

// predateFaultWatch lists the default pins of kinds that speak the run-scoped
// watch (BURNIN_FAULT_WATCH, #996) and whose image was built before it. A pin
// that moves to a build with the mode leaves this list with it.
var predateFaultWatch = []string{
	"sha256:af520609105f1200bb3a80996d8029c19d0eac748f753e52b2fef2b4bc2d3df6", // host-health v0.7.2, built from a226248777df
}

// PredatesFaultWatch reports whether ref is an image known to have no
// run-scoped fault watch. False says nothing about an image not listed.
func PredatesFaultWatch(ref string) bool {
	_, digest, _ := strings.Cut(ref, "@")
	return slices.Contains(predateFaultWatch, digest)
}

// VendorOf reports which vendor's hardware a kind's default image can measure.
//
// VendorAny means it measures no accelerator at all and therefore runs anywhere.
func VendorOf(kind contract.TestKind) (string, bool) {
	e, ok := defaults[kind]
	return e.Vendor, ok
}

// All returns every default, copied so a caller cannot edit the table.
//
// A mutable package-level map shared by two dispatchers is a way for one of them
// to change what the other runs.
func All() map[contract.TestKind]string {
	out := make(map[contract.TestKind]string, len(defaults))
	for k, v := range defaults {
		out[k] = v.Ref
	}
	return out
}

// WithoutDefault lists the kinds that deliberately have no image here, so a test
// can tell "decided against" from "forgotten".
//
// KindCustom exists so a user can point any image at the runner contract;
// inventing a default for it would defeat the point.
//
// KindFingerprintProbe, KindFabricSoak, KindPowerSwing and
// KindMemoryRetention have runner source in this repo but NO PUBLISHED IMAGE
// yet.
// Publishing is manual and hardware-gated by policy, and a default pointing at
// a tag that does not exist is worse than no default at all: it turns a
// plan-time error that names the problem into an ImagePullBackOff on every
// targeted node. Add it here the moment the tag is published, and delete this
// paragraph with it.
//
// power-swing and memory-retention joined this list at the same stage
// tcp-baseline and disk-io once occupied it: source exists, each Dockerfile
// builds (memory-retention's confirmed by a real local build; power-swing's
// unverified — see its own README), and neither has run on real hardware
// yet. A profile that wants either today must name spec.runner.image
// explicitly.
//
// KindXPUDiag is different in kind from the rest of this list, not degree: it
// is UNVERIFIED by design (#172, a deliberate spike, not a runner awaiting its
// first publish window) and this project has no Intel Data Center GPU to ever
// verify it on. Do not move it off this list on a schedule the way the others
// will move — only once docs/dev/spike-intel-xpu-manager.md's recommendation
// changes and a real device has run it.
func WithoutDefault() []contract.TestKind {
	return []contract.TestKind{
		contract.KindCustom, contract.KindFingerprintProbe,
		contract.KindFabricSoak, contract.KindPowerSwing, contract.KindMemoryRetention,
		contract.KindXPUDiag,
		// rvs-diag: the image builds and carries RVS, but nobody has run it on
		// AMD hardware, so there is no published tag a default could point at
		// (#169: not published until verified on hardware).
		contract.KindRVSDiag,
		// #542: source and a hardware-verified build (spark-043a), no published
		// tag yet. It joins defaults the moment one is published.
		contract.KindCPUBench,
		// #760: source in tree, no published tag and no hardware run yet.
		contract.KindCPUSoak, contract.KindDiskSoak,
		// #684: runner sources exist for both vendors (runners/hpl-mxp,
		// runners/hpl-mxp-rocm); neither has run on hardware, and no tag is
		// published.
		contract.KindHPLMxP,
		// #685: source and a CI-built image, never run on hardware. No pin
		// until a tag has been verified on a real fabric.
		contract.KindFabricBW,
		// #680: source and fixture tests against DMTF mockups only; no BMC has
		// been read by it and no tag exists.
		contract.KindRedfishOOB,
		// #764: source and fixture tests against DMTF mockups only; no node
		// has been cycled by it and no tag exists.
		contract.KindNodeCycle,
		// #649: source only. Neither the image nor the kernel has been built or
		// run on real hardware yet, so no tag exists to default to.
		contract.KindVRAMPattern,
		// #942: source and fake-sysfs tests only. Neither image has been
		// built or run on real hardware, so no tag exists to default to.
		contract.KindPCIeLinkSoak,
		// #944: source only. Neither the image nor the cuFile path has been
		// built or run on real hardware yet, so no tag exists to default to.
		contract.KindGPUDirectStorage,
		// #941: source and simulated-device tests only. Neither image has run
		// on NVLink or XGMI hardware, so no tag exists to default to.
		contract.KindP2PLinkSoak,
	}
}

// Resolve picks the image that runs a test on a node of a given vendor.
//
// THIS IS THE ONE LADDER, and it is here rather than in either dispatcher for
// the reason this whole package exists: the operator is not the only thing that
// runs these images. A bare-metal path runs the same runners on a host that is
// not a cluster member, and when it kept its own copy of the resolution it
// resolved a DIFFERENT image for the same test on the same hardware — the exact
// failure the package comment above already records once, reintroduced through
// imagesByVendor. Two dispatchers, one ladder.
//
// vendor is what the node said about itself: NodeFingerprint's derived vendor in
// the cluster, hostinfo's PCI-derived vendor on bare metal. EMPTY MEANS UNKNOWN
// and is not a mismatch — a node nothing has fingerprinted declared nothing, and
// absence is not a declaration. That case is every cluster before this field
// existed and it resolves exactly as it did then.
//
// The order is: an explicit image, then the vendor's own entry, then the kind's
// default — but only if the default can actually measure this node.
func Resolve(kind contract.TestKind, runner *api.RunnerSpec, vendor string) (string, error) {
	if runner != nil && runner.Image != "" {
		// Pinned by the author for every node. Their call, including on a mixed
		// fleet, and no vendor check applies: naming an image IS the declaration.
		return runner.Image, nil
	}
	if runner != nil {
		for _, vi := range runner.ImagesByVendor {
			if vi.Vendor == vendor && vi.Image != "" {
				return vi.Image, nil
			}
		}
	}

	// THE FALL-THROUGH IS A CLAIM ABOUT HARDWARE, so it is checked.
	//
	// Before the vendor column this branch was unconditional, and since every
	// built-in default is an NVIDIA image, `imagesByVendor: [{nvidia: ...}]` on
	// an AMD node quietly pulled the NVIDIA one. What happens next belongs to the
	// runner and ranges from wasteful to catastrophic: a well-behaved runner
	// exits 3 (Error, unjudged, retryable — fine); compute-smoke v0.1.0 is on
	// record exiting 1 for exactly "no usable CUDA device", which is a permanent
	// hardware indictment with the retry budget unspent; and a runner exiting 2
	// with a declared _SKIP marker reports acceptance as not-applicable to
	// hardware nobody measured.
	//
	// UNKNOWN VENDOR IS NOT A MISMATCH. A node nothing has fingerprinted declared
	// nothing, and absence is not a declaration — that case is every cluster
	// before this field existed and resolves exactly as it did then. The refusal
	// fires only where the node positively declared a vendor and the image
	// positively declared it cannot measure it. Two declarations, not an
	// inference.
	if ref := vendorDefaults[vendor][kind]; ref != "" {
		return ref, nil
	}
	e, hasDefault := defaults[kind]
	if hasDefault && (e.Vendor == VendorAny || vendor == "" || e.Vendor == vendor) {
		return e.Ref, nil
	}

	// Unresolvable. An ERROR — machinery, hardware unjudged, retryable — and
	// never a Fail, and never a skip: a node silently not being tested is how a
	// fleet gets certified without being measured.
	if kind == contract.KindXPUDiag {
		return "", fmt.Errorf(
			"kind %q is parked: the Intel path is unsupported until Intel hardware is available to "+
				"verify it (#695, #474), so it has no default image. Set spec.runner.image to run your own build",
			kind)
	}
	if runner != nil && len(runner.ImagesByVendor) > 0 {
		// The author has already shown they know about the field: they listed
		// some vendors and not this one, which on a mixed fleet is far more
		// likely to be an oversight than a decision. Reported separately because
		// the fix is different.
		return "", fmt.Errorf(
			"no image for vendor %s on kind %q: spec.runner.imagesByVendor lists %s, and %s. "+
				"Add a %s entry, or set spec.runner.image to pin one image for every node",
			vendorOrUnknown(vendor), kind, listVendors(runner.ImagesByVendor),
			defaultClause(e, hasDefault), vendorOrUnknown(vendor))
	}
	if !hasDefault {
		return "", fmt.Errorf("no default runner image for kind %q — set spec.runner.image", kind)
	}
	return "", fmt.Errorf(
		"no image for vendor %s on kind %q: %s, and spec.runner.imagesByVendor is not set. "+
			"Add a %s entry to it, or set spec.runner.image to pin one image for every node",
		vendorOrUnknown(vendor), kind, defaultClause(e, hasDefault), vendorOrUnknown(vendor))
}

// defaultClause says what the built-in default can do for this node, which is
// the half of the message that tells the reader whether adding an entry is
// even necessary.
func defaultClause(e image, hasDefault bool) string {
	if !hasDefault {
		return "this kind has no built-in default to fall back to"
	}
	return fmt.Sprintf("the built-in default measures %q hardware", e.Vendor)
}

// vendorOrUnknown keeps an empty vendor from rendering as `vendor ""`, which
// sends the reader looking for a typo in their YAML. The real problem is that
// nothing established what this node is.
//
// Worded for BOTH dispatchers, because both call this: in a cluster the vendor
// comes from a NodeFingerprint, on bare metal from the PCI bus.
func vendorOrUnknown(vendor string) string {
	if vendor == "" {
		return `"unknown" (nothing established an accelerator vendor for this node — ` +
			`no fingerprint in-cluster, no PCI vendor match on bare metal)`
	}
	return `"` + vendor + `"`
}

// listVendors renders the declared vendors in a stable order for a message.
func listVendors(list []api.VendorImage) string {
	names := make([]string, 0, len(list))
	for _, vi := range list {
		names = append(names, vi.Vendor)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
