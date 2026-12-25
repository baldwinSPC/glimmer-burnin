// Package runner parses what a burn-in runner container reports.
//
// A runner's contract is deliberately small: an exit code, and key=value pairs
// on stdout. That is all a runner has to implement in any language, which is
// what keeps the vendor seam at the image boundary rather than in the
// reconciler.
//
// # The unmeasurable sentinel
//
// One value is reserved: "n/a", case-insensitively. A runner emits
// "eccErrors=n/a" to DECLARE that it looked and this hardware cannot produce
// that measurement at all — NVIDIA GB10 exposes no ECC to NVML, so there is no
// counter to read, and reporting 0 would be a lie about a quantity nobody
// measured. Such a key lands in Result.Unmeasurable, never in Result.Metrics,
// so Numeric() still cleanly reports "not a number" for it and no threshold can
// accidentally compare against it.
//
// The declaration is the whole point, and OMISSION IS NOT ONE. A metric that
// simply never appears fails its threshold closed, exactly as before; only an
// explicit "n/a" can relax a RequiredIfMeasurable gate (see pkg/verdict and
// api/v1alpha1.Applicability). A runner that cannot even look — a probe that
// timed out, a driver that did not answer — must omit the key rather than
// declare it unmeasurable, because "we could not look" and "there is nothing
// here to look at" are different claims about the hardware.
//
// This is public and free of Kubernetes types — genuinely, unlike pkg/verdict,
// which depends on api/v1alpha1 (issue #274). A separate,
// pre-Kubernetes burn-in path runs the SAME runner images, and if the two
// dispatchers derived different metrics from identical output they would reach
// different verdicts about the same hardware. One brain, two dispatchers.
package runner

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Verdict is what a runner's exit code means.
type Verdict string

const (
	// VerdictPass is exit 0: the test ran and the hardware passed.
	VerdictPass Verdict = "Pass"
	// VerdictFail is exit 1: the test ran and the hardware failed.
	VerdictFail Verdict = "Fail"
	// VerdictSkip is exit 2: the test does not apply to this hardware.
	//
	// Skip must stay distinct from Fail. A node that cannot run a test has not
	// failed it, and collapsing the two is the false-negative that made healthy
	// Sparks look broken.
	VerdictSkip Verdict = "Skip"
	// VerdictError is any other exit code: the runner itself malfunctioned, so
	// the hardware is unjudged. Distinct from Fail, which is a real verdict.
	VerdictError Verdict = "Error"
)

// VerdictFor maps an exit code to its meaning, FROM THE EXIT CODE ALONE.
//
// Exit 2 is the one code this is not sufficient for, and callers deciding a real
// verdict should use Parse instead. An unrecovered Go panic — and every Go
// runtime fatal error, including out-of-memory, concurrent map writes and stack
// exhaustion — terminates the process with status 2. A crashed runner therefore
// arrives here indistinguishable from one that deliberately skipped, and Skip is
// the worst possible place for that to land: it is never retried, it does not
// affect the run's verdict, and it reports the node as one the test did not
// apply to. See DeclaresSkip.
func VerdictFor(exitCode int) Verdict {
	switch exitCode {
	case 0:
		return VerdictPass
	case 1:
		return VerdictFail
	case 2:
		return VerdictSkip
	default:
		return VerdictError
	}
}

// skipMarker matches a runner's positive declaration that it skipped: an
// upper-case token ending in _SKIP at the start of a line. Every runner in this
// repository that can legitimately skip already prints one — FP4_GEMM_SKIP,
// NCCL_SKIP, IB_WRITE_BW_SKIP, GPUDIRECT_RDMA_SKIP, STRESSAPPTEST_SKIP,
// DCGM_DIAG_SKIP, MEMORY_BW_SKIP, CLOCKPROBE_SKIP — so requiring it codifies
// what they already do rather than asking anything new of them.
var skipMarker = regexp.MustCompile(`(?m)^[A-Z][A-Z0-9_]*_SKIP\b`)

// DeclaresSkip reports whether the runner's output positively declares a skip.
//
// This exists because exit 2 by itself cannot be trusted. A skip is a CLAIM
// ABOUT THE HARDWARE — "acceptance does not apply to this node" — and this
// project's rule is that a runner may only declare what it positively
// established. The same rule already governs the `n/a` unmeasurable sentinel,
// where absence is likewise not a declaration.
//
// The camouflage this defeats is close to perfect otherwise. A panicking Go
// runner exits 2 and, because a container log merges stdout and stderr, its
// output is a stack trace with no key=value line at all — byte-for-byte the
// shape of a legitimate skip, whose normal form is exactly "no metrics". The
// stored Message becomes a stack frame like "/src/main.go:132 +0x1d", which
// reads as nothing in particular.
//
// The marker is looked for in the runner's OWN lines only. Fenced artifact
// payloads are evidence the runner carried out, not statements it made, so a
// line inside one that happens to start with FOO_SKIP (a log excerpt, a captured
// tool report) declares nothing. It is the same split Parse applies before the
// metric scan.
//
// The marker is still honoured on ANY such line, not only the last: a container
// log merges stderr into stdout and every runner here logs prose to stderr after
// printing its marker, so demanding it be last would turn honest skips into
// Errors.
func DeclaresSkip(stdout string) bool {
	_, lines := extractArtifacts(stdout)
	return declaresSkipIn(lines)
}

// declaresSkipIn is DeclaresSkip over lines extractArtifacts already separated
// from the artifact payloads.
func declaresSkipIn(lines []string) bool {
	return skipMarker.MatchString(strings.Join(lines, "\n"))
}

// passMarker matches a runner's positive declaration that it passed: an
// upper-case token ending in _PASS at the start of a line — FP4_GEMM_PASS,
// NCCL_PASS, CPU_BENCH_PASS. The pass-side twin of skipMarker.
var passMarker = regexp.MustCompile(`(?m)^[A-Z][A-Z0-9_]*_PASS\b`)

// DeclaresPass reports whether the runner's output positively declares a pass.
//
// It is what lets a runner with nothing to MEASURE still say it looked: a pass
// marker is a statement the runner chose to print, which a process killed
// before its first line never makes. See Result.Silent.
//
// Like DeclaresSkip, it reads the runner's OWN lines only: a FOO_PASS line
// inside a fenced artifact (a captured tool log) is not this runner vouching
// that it looked, and must not lift a silent exit 0 into a pass.
func DeclaresPass(stdout string) bool {
	_, lines := extractArtifacts(stdout)
	return declaresPassIn(lines)
}

// declaresPassIn is DeclaresPass over lines extractArtifacts already separated
// from the artifact payloads.
func declaresPassIn(lines []string) bool {
	return passMarker.MatchString(strings.Join(lines, "\n"))
}

// Unmeasurable is the reserved metric VALUE with which a runner declares that
// this hardware cannot produce a measurement at all. Matched
// case-insensitively, after trimming.
const Unmeasurable = "n/a"

// Result is one runner execution, parsed.
type Result struct {
	Verdict  Verdict
	ExitCode int
	// Metrics are keyed by CANONICAL name (see pkg/contract), not by whatever
	// the runner printed. Empty whenever Verdict is Error: see Partial.
	Metrics map[string]string
	// Partial is what an execution that ended in Error printed as key=value
	// lines, by canonical name: the progress snapshots a soak prints every
	// interval, a stage breadcrumb, the identity it read before it gave up.
	// The runner contract gives an Error no measurand (nothing finished, so
	// nothing was measured), and a snapshot is the run so far, not its
	// measurement. A Skip keeps its key=value lines in Metrics: what it prints
	// is the identity it read to decide the part is out of scope, which no
	// gate is evaluated against on that path.
	//
	// It is NEVER read by a gate. Its one reader is the interrupted-fault rule
	// (verdict.InterruptedFaults), which takes only windowed fault counts
	// under a ceiling: a count observed before the run was ended is a lower
	// bound, so it can prove a fault and can never help a part pass.
	//
	// Metrics and Partial are never both non-empty. See WithholdMeasurands.
	Partial map[string]string
	// Unmeasurable is the set of canonical names the runner explicitly declared
	// unmeasurable on this hardware (the "n/a" sentinel). It is kept SEPARATE
	// from Metrics, and the two are disjoint: an unmeasurable name has no
	// value, so storing one would invent the measurement the sentinel exists to
	// deny. Only a name in here can relax a RequiredIfMeasurable threshold; a
	// name in neither map fails closed.
	Unmeasurable map[string]bool
	// Message is the last line that was not a key=value pair — usually a
	// marker or an error string. Kept because a failing runner's most useful
	// output is rarely a metric.
	Message string
	// InvalidNames lists canonical names that failed contract validation. They
	// are reported rather than silently dropped: a runner emitting an unusable
	// name should be visible, not invisible.
	InvalidNames []string
	// Artifacts are the non-metric evidence the runner fenced on stdout — a
	// dcgmi JSON document, a captured topology. Never part of a verdict; see
	// artifact.go.
	Artifacts []Artifact
	// UndeclaredSkip records that the runner exited 2 without declaring a skip,
	// so Verdict is Error rather than Skip. Kept as a field rather than left
	// implicit because the two readings send an engineer to opposite places: a
	// real skip means "this node is out of scope", and this means "the runner
	// died and the node is unjudged". A consumer reporting the verdict should
	// say which it is looking at.
	UndeclaredSkip bool
	// DeclaredPass records that stdout carried a pass marker (DeclaresPass).
	// It is the only non-metric output that counts as the runner having said
	// something; see Silent.
	DeclaredPass bool
	// PerNode is each node's OWN readings, keyed by node, when this Result is
	// the combination of several nodes' reports (a Pair or Group execution).
	// A runner's own output never sets it; the operator's fold does. Metrics
	// above is what thresholds are judged on; this is what each node said.
	PerNode map[string]map[string]string
}

// IsUnmeasurable reports whether the runner declared this metric unmeasurable
// on the hardware it ran against.
func (r Result) IsUnmeasurable(name string) bool { return r.Unmeasurable[name] }

// WithholdMeasurands moves Metrics into Partial when the verdict is Error, and
// returns the result unchanged otherwise. Parse applies it; a
// dispatcher that turns a result into an Error after parsing (a pod killed at
// its deadline, a log it could not read) applies it again, so an Error
// carries no measurand however it became one.
func (r Result) WithholdMeasurands() Result {
	if r.Verdict != VerdictError {
		return r
	}
	return r.Withhold()
}

// Withhold moves Metrics into Partial whatever the verdict. It is for a
// dispatcher whose verdict on the execution is Error although the runner's was
// not (a soak window that stopped short, a run its watchdog ended).
func (r Result) Withhold() Result {
	if len(r.Metrics) == 0 {
		return r
	}
	partial := make(map[string]string, len(r.Partial)+len(r.Metrics))
	for k, v := range r.Partial {
		partial[k] = v
	}
	for k, v := range r.Metrics {
		partial[k] = v
	}
	r.Partial = partial
	r.Metrics = map[string]string{}
	return r
}

// Printed is every key=value the runner printed with a value, judged or not:
// Metrics, or Partial when the verdict withheld them. Only the interrupted-
// fault rule may read it; a gate reads Metrics.
func (r Result) Printed() map[string]string {
	if len(r.Partial) == 0 {
		return r.Metrics
	}
	out := make(map[string]string, len(r.Partial)+len(r.Metrics))
	for k, v := range r.Partial {
		out[k] = v
	}
	for k, v := range r.Metrics {
		out[k] = v
	}
	return out
}

// ReportedNothing reports whether the parse found NO key=value line at all: no
// metric, no "n/a" declaration, not even a name the contract rejected. Half of
// the runner contract came back — the exit code — and the other half is simply
// absent.
//
// This is deliberately NOT "the metric a threshold names is missing", and the
// difference is the whole point. A runner that printed forty numbers and
// omitted the forty-first looked at this hardware; that omission is a real
// missing measurement and pkg/verdict fails it closed, as it must. A runner
// that printed nothing measured nothing — it was killed, evicted, or died
// before its first line — and there is no hardware verdict to be drawn from it
// at any exit code. A dispatcher must not let fail-closed evaluation
// manufacture one out of the absence.
//
// It lives here rather than in a dispatcher because both dispatchers parse with
// this package, and a predicate this load-bearing must not be re-derived — two
// callers disagreeing about whether a runner reported anything is two callers
// disagreeing about whether a node is broken.
//
// Partial does not count: an Error reported no measurand, whatever it printed,
// so nothing (a node agent's window, say) is merged into one.
func (r Result) ReportedNothing() bool {
	return len(r.Metrics) == 0 && len(r.Unmeasurable) == 0 && len(r.InvalidNames) == 0
}

// Silent reports whether the runner reported nothing AND declared no pass: no
// key=value line, no "n/a", and no `*_PASS` marker. An exit 0 in this shape is
// not a pass a dispatcher may record when OutputRequired says the kind owes
// output — the runner may as well have been killed before it printed, which is
// exactly what a SIGTERM, an eviction or an OOM-killed child looks like.
//
// ReportedNothing alone is the test for a gated test, whose thresholds need
// METRICS and are not satisfied by a marker. This is the test for a
// thresholdless one — a baseline or evidence-only test — where the absence of
// a gate used to mean the absence of any check at all, so a runner that printed
// nothing passed.
func (r Result) Silent() bool { return r.ReportedNothing() && !r.DeclaredPass }

// SilentPassMessage is what both dispatchers record for an exit 0 that was
// Silent on a kind that owes output.
const SilentPassMessage = "runner exited 0 but reported nothing — no key=value line, no n/a declaration " +
	"and no *_PASS marker — so it measured nothing; no verdict (a runner killed or evicted before it " +
	"printed looks like this)"

// OutputRequired reports whether an exit 0 of this kind must come with output
// (see Silent) to count as a pass.
//
// Every built-in kind does: this project ships those runners and every one of
// them prints its measurements, so silence is a runner that died, not one that
// had nothing to say. A custom or unrecognised kind is somebody else's image,
// which may legitimately report by exit code alone, and keeps that behaviour
// unless its spec sets requireOutput.
func OutputRequired(kind contract.TestKind, requireOutput bool) bool {
	return requireOutput || kind.IsBuiltIn()
}

// aliases maps a runner's own key to the canonical metric name, for the cases
// generic normalisation cannot reach. Keyed by TestKind.
//
// Generic snake_case → lowerCamelCase handles nearly everything
// ("nonfinite_count" → "nonfiniteCount", "elapsed_ms" → "elapsedMs"). An entry
// is only needed where the runner's key is not merely a different spelling of
// the canonical name. Three situations need one:
//
//  1. The key names no measurand. "tflops" is a bare unit; nothing can be
//     derived from it, so it can only be mapped.
//  2. The key's unit differs in CASE from the registered suffix. "gbs" folds to
//     "Gbs", which is not the registered "GBs", so "h2d_bandwidth_gbs" would
//     normalise to a name UnitOf() reads as dimensionless — a bandwidth
//     recorded as a bare number. This is the quiet one, and it is why nearly
//     every bandwidth runner needs an entry.
//  3. The tool's own vocabulary differs from ours. gpu_burn's "errors" are
//     miscompares; stressapptest's "hardware_incidents" are memory errors.
//
// Every value here is a name this project mints, so every value must be
// registered in pkg/contract — enforced by TestAliasTargetsAreRegistered.
// Within one kind, two keys must never map to the same canonical name: parsing
// is last-occurrence-wins, so a collision would silently discard one of two
// real measurements.
var aliases = map[string]map[string]string{
	"compute-smoke": {
		"tflops": "throughputTflops",
		// #952, as for vram-pattern: both compute-smoke images wrap the burst
		// in mem_health.h and print the soak family's raw Xid keys.
		"xid_count":       "xidEvents",
		"xid_fatal_count": "xidFatalEvents",
	},

	// Measured against a real GB10 capture (runners/gemm-sweep/testdata,
	// issue #265): the runner emitted five keys nothing had registered, so a
	// threshold on any of them could never be evaluated. Two of the five are
	// simply a different spelling of a name that already exists and belong
	// here; the other three are genuinely new quantities and were registered in
	// pkg/contract instead.
	"gemm-sweep": {
		// Seconds, and the registry spells that suffix "S" — `windowSeconds`
		// would normalise to a name whose unit the grammar cannot see, so it
		// would be treated as dimensionless and silently unregistered.
		"window_seconds": "sampleWindowS",
		// The same count gpu-burn reports under the same canonical name; a
		// second name for one quantity is a quantity that eventually disagrees
		// with itself.
		"gemm_iterations": "iterationsCompleted",
		// #544. "mhz" folds to "Mhz", not the registered "MHz" suffix.
		"sm_clock_mhz": "smClockMHz",
		// #952, as for vram-pattern.
		"xid_count":       "xidEvents",
		"xid_fatal_count": "xidFatalEvents",
	},

	// #649. "gb" folds to "Gb", not the registered "GB" suffix, so the tested
	// capacity would otherwise be stored as a bare number.
	"vram-pattern": {
		"vram_tested_gb": "vramTestedGB",
		// #952: vram-pattern, memory-bw, clockprobe and gemm-sweep watch the
		// kernel log through the soak family's kmsg_watch.h (via mem_health.h)
		// and print the same raw keys, so they take the soak's aliases.
		"xid_count":       "xidEvents",
		"xid_fatal_count": "xidFatalEvents",
	},

	// #942. "gbs" folds to "Gbs", not the registered "GBs" suffix, so every
	// bandwidth would otherwise be stored as a bare number; and the soak
	// family's kernel-log keys, read the same way from the same kmsg_watch.h.
	"pcie-link-soak": {
		"pcie_bandwidth_min_gbs": "pcieBandwidthMinGBs",
		"pcie_h2d_min_gbs":       "pcieH2dMinGBs",
		"pcie_d2h_min_gbs":       "pcieD2hMinGBs",
		"pcie_h2d_mean_gbs":      "pcieH2dMeanGBs",
		"pcie_d2h_mean_gbs":      "pcieD2hMeanGBs",
		"xid_count":              "xidEvents",
		"xid_fatal_count":        "xidFatalEvents",
	},

	// #944. "gbs" folds to "Gbs" and "gb" to "Gb", not the registered "GBs"
	// and "GB" suffixes.
	"gpudirect-storage": {
		"gds_write_bandwidth_gbs": "gdsWriteBandwidthGBs",
		"gds_read_bandwidth_gbs":  "gdsReadBandwidthGBs",
		"gds_verified_gb":         "gdsVerifiedGB",
	},

	"gpu-burn": {
		// gpu_burn calls a mismatched result an "error"; ours is the more
		// specific word, and keeping it distinct from eccErrors matters — a
		// miscompare with no ECC event is the silent-corruption case.
		"errors":     "miscompares",
		"iterations": "iterationsCompleted",
		// Sustained across the burn, so NOT throughputTflops: that name is
		// reserved for the unwarmed single launch and is marked unsafe to
		// threshold on. Mapping here would make a real benchmark ungateable.
		"tflops": "sustainedThroughputTflops",
		// The SAME alias host-health already declares for the SAME quantity,
		// read from the SAME source (/dev/kmsg) — this kind's own copy of it,
		// scoped to this test's own load window rather than to a Node-scope
		// probe's shorter one. See kmsg/kmsg_watch.h's header comment.
		"xid_count":       "xidEvents",
		"xid_fatal_count": "xidFatalEvents",
		// The same quantity host-health and dcgm-diag publish under this name: a
		// delta over the window, here this test's own load window.
		"pcie_replay_count": "pcieReplayErrors",
		// #679: soak_core.cuh prints p2p-link-soak's SXid and NVLink keys
		// (kmsg_watch.h, nvlink_health.h). "sxid" folds to "Sxid", and NVML's
		// "MBps" to "Mbs" rather than "MBs".
		"sxid_fatal_count":          "sxidFatalEvents",
		"nvlink_link_speed_min_mbs": "nvlinkLinkSpeedMinMBs",
	},

	"dcgm-diag": {
		"tests_failed": "diagTestsFailed",
		// No tests_warned entry: generic normalisation already produces
		// testsWarned, and TestAliasEntriesAreNecessary rejects an alias that is
		// merely a respelling. What #323 was actually missing was the REGISTRY
		// entry — the name reached the envelope all along, but nothing declared
		// it, so ValidateThresholds warned anyone who gated on it and no
		// consumer could discover it existed.
		// No xid_errors entry, deliberately. This runner used to publish a
		// subtraction of two DCGM_FI_DEV_XID_ERRORS readings under xidEvents,
		// but that field holds the last Xid CODE rather than a count, so the
		// subtraction was not a number of anything (#311). It now emits
		// last_xid_code, which normalises to lastXidCode without an alias
		// because that is merely a different spelling. xidEvents is derived
		// from /dev/kmsg by counting events — host-health does this over its
		// own Node-scope window, and the soak family ("thermal-soak",
		// "gpu-burn" below) does it independently over each test's own load
		// window. See pkg/contract's xidEvents doc comment for why two sources
		// counting their own separate windows is safe rather than a repeat of
		// this same bug.
		"pcie_replay_count": "pcieReplayErrors",
		"rows_remapped":     "remappedRows",
		// DCGM reports correctable (SBE) and uncorrectable (DBE) ECC counts
		// separately and they mean different things: a handful of SBEs is a
		// working part, one DBE is a failing one. Neither is "eccErrors", and
		// aliasing both to it would collide and silently drop one. They are
		// left to generic normalisation as eccSbeTotal / eccDbeTotal, honest
		// about being two numbers. eccDbeTotal is registered so a profile can
		// gate it (#950); eccSbeTotal stays unregistered evidence.
	},

	// rvs-diag shares dcgm-diag's vocabulary for the suite-level tallies. A
	// module is the unit RVS reports, as a subtest is DCGM's, so tests_failed
	// is a COUNT of modules that failed, not a verdict.
	"rvs-diag": {
		"tests_failed": "diagTestsFailed",
	},

	"memory-bw": {
		"h2d_bandwidth_gbs": "hostToDeviceBandwidthGBs",
		"d2h_bandwidth_gbs": "deviceToHostBandwidthGBs",
		"d2d_bandwidth_gbs": "deviceToDeviceBandwidthGBs",
		// The peer matrix. Aliased for the same reason as the three above: the
		// runner spells its unit "gbs", and normalisation would produce "Gbs"
		// — gigaBITS — for a figure that is gigaBYTES.
		"peer_read_bandwidth_gbs":  "peerReadBandwidthGBs",
		"peer_write_bandwidth_gbs": "peerWriteBandwidthGBs",
		"memory_bandwidth_gbs":     "memoryBandwidthGBs",
		// #543: the triad over cudaMallocManaged memory, same unit spelling.
		"managed_memory_bandwidth_gbs": "managedMemoryBandwidthGBs",
		// #952, as for vram-pattern.
		"xid_count":       "xidEvents",
		"xid_fatal_count": "xidFatalEvents",
	},

	"host-health": {
		// Fabric error counters. The runner's keys are already lowerCamelCase
		// after normalisation, so only the ones whose spelling would land wrong
		// are aliased here; the rest fall through to snakeToLowerCamel.
		"ib_counters_saturated": "fabricCountersSaturated",
		"ib_saturated_counters": "fabricSaturatedCounters",
		"ib_counter_status":     "fabricCounterStatus",
		"nic_link_down":         "nicLinkDownEvents",
		"pcie_replay_count":     "pcieReplayErrors",
		"xid_count":             "xidEvents",
		"xid_fatal_count":       "xidFatalEvents",
		"amdgpu_fatal_count":    "amdgpuFatalEvents",
		// #317. "count" would normalise to amdgpuPageFaultCount; the registered
		// windowed-event spelling is Events, as for amdgpuFatalEvents.
		"amdgpu_page_fault_count": "amdgpuPageFaultEvents",
		"rows_remapped":           "remappedRows",
		// #628. host-health's ecc_errors is the UNCORRECTED total since the
		// counter was last reset — the part's history. The soak family prints
		// the same raw key for a different measurand (corrected + uncorrected,
		// differenced over its own load window), and that one keeps eccErrors.
		// Two measurands under one name could not share an Aggregation, so a
		// segmented soak either summed a lifetime total or kept only the last
		// window of a delta.
		"ecc_errors": "eccUncorrectedLifetime",
	},

	"thermal-soak": {
		// The registered temperature and power metrics are already defined as
		// the peak observed during the test, so the runner's "peak_" keys are
		// the same measurand under a different spelling.
		"peak_temp_c":    "gpuTempC",
		"peak_power_w":   "powerDrawW",
		"throttle_count": "throttleEvents",
		// "soak_seconds" would normalise to soakSeconds, whose lowercase "s"
		// is not the Seconds suffix — a duration stored as dimensionless.
		"soak_seconds": "elapsedS",
		// See the identical entry and comment under "gpu-burn" — the two kinds
		// share kmsg/kmsg_watch.h and print the same raw key.
		"xid_count":                 "xidEvents",
		"xid_fatal_count":           "xidFatalEvents",
		"pcie_replay_count":         "pcieReplayErrors",
		"sxid_fatal_count":          "sxidFatalEvents",
		"nvlink_link_speed_min_mbs": "nvlinkLinkSpeedMinMBs",
	},

	// power-swing shares thermal-soak's and gpu-burn's engine (soak_core.cuh)
	// and prints the SAME raw spellings for the measurands the three kinds
	// share, so this table is identical to "thermal-soak"'s — kept as its own
	// entry rather than reused, because the alias table is keyed by TestKind
	// and parsing is scoped per kind. The swing_* keys this kind adds
	// (swing_transitions, swing_worst_post_ramp_clock_pct,
	// swing_peak_ramp_power_w, swing_new_throttle_events,
	// swing_new_throttle_reasons) need no entry here: generic
	// snake_case -> lowerCamelCase already lands on exactly their registered
	// spellings.
	"power-swing": {
		"peak_temp_c":               "gpuTempC",
		"peak_power_w":              "powerDrawW",
		"throttle_count":            "throttleEvents",
		"soak_seconds":              "elapsedS",
		"xid_count":                 "xidEvents",
		"xid_fatal_count":           "xidFatalEvents",
		"pcie_replay_count":         "pcieReplayErrors",
		"sxid_fatal_count":          "sxidFatalEvents",
		"nvlink_link_speed_min_mbs": "nvlinkLinkSpeedMinMBs",
	},

	// #941. "gbs" folds to "Gbs", not the registered "GBs" suffix, so the
	// bandwidth floor would otherwise be stored as a bare number. The xid keys
	// are the soak family's, from the same kmsg/kmsg_watch.h.
	"p2p-link-soak": {
		"p2p_link_min_bandwidth_gbs": "p2pLinkMinBandwidthGBs",
		"xid_count":                  "xidEvents",
		"xid_fatal_count":            "xidFatalEvents",
		"sxid_fatal_count":           "sxidFatalEvents",
		// #679: NVML's "MBps", which folds to "Mbs" rather than "MBs".
		"nvlink_link_speed_min_mbs": "nvlinkLinkSpeedMinMBs",
	},

	"nccl": {
		// nccl-tests' own column names. Both are GB/s there; the unit is
		// implicit in the tool's output and explicit in ours.
		"algbw":       "algBandwidthGBs",
		"busbw":       "busBandwidthGBs",
		"wrong_count": "miscompares",
	},

	"ib-write-bw": {
		// perftest's BW average / BW peak columns. perftest is dual-licensed
		// GPL/BSD and is consumed here under the BSD option (see NOTICE).
		"bw_average": "bandwidthGbps",
		"bw_peak":    "peakBandwidthGbps",
		// The latency tail. "latency_us" stays the MEAN, unchanged, so every
		// existing profile keeps meaning what it meant; the percentile and the
		// extremes are new names rather than a redefinition of that one.
		"latency_min_us": "minLatencyUs",
		"latency_max_us": "maxLatencyUs",
		"latency_p99_us": "p99LatencyUs",
		"msg_rate_mpps":  "messageRateMpps",
	},

	"gpudirect-rdma": {
		// ib_write_bw --use_cuda: the same link measurand as ib-write-bw, so
		// the same canonical name. A separate name would imply a separate
		// quantity and split the fleet's history in two.
		"bw_average": "bandwidthGbps",
		"t_avg_usec": "latencyUs",
	},

	"clockprobe": {
		// "mhz" folds to "Mhz", which is not the registered "MHz" suffix, so
		// every clock would otherwise land as a dimensionless number.
		"sm_clock_mhz":          "smClockMHz",
		"mem_clock_mhz":         "memClockMHz",
		"rated_boost_clock_mhz": "ratedBoostClockMHz",
		"rated_mem_clock_mhz":   "ratedMemClockMHz",
		// mem_clock_pct needs no entry: "pct" already normalises to the
		// registered "Pct" suffix, so generic snake_to_lowerCamel already lands
		// on memClockPct.
		// #952, as for vram-pattern.
		"xid_count":       "xidEvents",
		"xid_fatal_count": "xidFatalEvents",
	},

	"memory-stress": {
		// stressapptest (Apache-2.0) is the sanctioned memory stressor; the
		// GPL tools in this space cannot be shipped here.
		"hardware_incidents":  "memoryErrors",
		"sdc_count":           "sdcDetections",
		"read_bandwidth_mbs":  "readBandwidthMBs",
		"write_bandwidth_mbs": "writeBandwidthMBs",
		// The shared kernel-log watch (zz_kernsig.go, pkg/kernsig), scoped to
		// this test's own load window, with host-health's spellings; the
		// per-class kmsg_*_events keys need no alias.
		"xid_count":          "xidEvents",
		"xid_fatal_count":    "xidFatalEvents",
		"amdgpu_fatal_count": "amdgpuFatalEvents",
	},
	// The three below carry the same shared kernel-log watch over their own
	// load window.
	"disk-io":          kernelLogWatchAliases,
	"fabric-soak":      kernelLogWatchAliases,
	"memory-retention": kernelLogWatchAliases,
}

// kernelLogWatchAliases are the keys the shared kernel-log watch (zz_kernsig.go)
// prints whose generic normalisation would land on the wrong name, for a kind
// whose other keys need no alias.
var kernelLogWatchAliases = map[string]string{
	"xid_count":          "xidEvents",
	"xid_fatal_count":    "xidFatalEvents",
	"amdgpu_fatal_count": "amdgpuFatalEvents",
}

// Aliases returns a copy of the kind's alias table: the runner's own key, mapped
// to the canonical name it is recorded under. A kind with no table answers nil.
// It exists so the generated runner reference (hack/refdocs) can show the
// mapping without a second copy of it.
func Aliases(kind string) map[string]string {
	t, ok := aliases[kind]
	if !ok {
		return nil
	}
	out := make(map[string]string, len(t))
	for k, v := range t {
		out[k] = v
	}
	return out
}

// Parse turns a runner's stdout and exit code into a Result.
//
// kind selects the alias table. An unknown or custom kind still gets the
// generic key=value scan — that scan IS the runner contract, and a custom
// runner honouring it should not be punished — but gets no kind-specific
// mapping, since only the kind's author knows what its keys mean.
func Parse(kind, stdout string, exitCode int) Result {
	res := Result{
		Verdict:      VerdictFor(exitCode),
		ExitCode:     exitCode,
		Metrics:      map[string]string{},
		Unmeasurable: map[string]bool{},
	}
	// A skip must be DECLARED, not merely exited. Exit 2 with nothing claiming a
	// skip is a runner that died on the way — most often a Go panic or runtime
	// fatal error, both of which exit 2 — and that is an Error: the hardware is
	// unjudged, the retry budget is available, and the run does not settle
	// Passed around a node nobody measured.
	//
	// It fails towards Error rather than towards Skip on purpose. Error is the
	// recoverable mistake — a runner that skips honestly but forgets the marker
	// is reported as unjudged and retried, which is visible and cheap. The
	// opposite mistake certifies a fleet nobody looked at.
	//
	// Fenced artifacts are lifted out FIRST, and their payload lines never reach
	// the skip check or the scanner below. A dcgmi JSON document is full of
	// `"key": value` lines and several would parse as metrics — so without this,
	// a runner returning evidence would silently rewrite its own measurements —
	// and a payload line that looks like a marker must not declare a skip.
	artifacts, lines := extractArtifacts(stdout)
	res.Artifacts = artifacts
	if exitCode == 2 && !declaresSkipIn(lines) {
		res.Verdict = VerdictError
		res.UndeclaredSkip = true
	}
	res.DeclaredPass = declaresPassIn(lines)
	kindAliases := aliases[kind]

	unregistered := ""
	if exitCode == 2 && res.Verdict == VerdictSkip {
		if ok, want := skipAllowedFor(kind, declaredSkipMarkers(lines)); !ok {
			// A marker, but not one this built-in kind's runners can print (see
			// SkipMarkers). Exit 2 beside it is as likely a crash as a skip, so
			// it is an Error; the message is set after the scan below, which
			// would otherwise overwrite it with the runner's last line.
			res.Verdict = VerdictError
			unregistered = fmt.Sprintf("runner exited 2 declaring %s, which is not a skip marker the %q runner "+
				"can print (%s) — not a recognised skip, so the hardware is UNJUDGED",
				strings.Join(declaredSkipMarkers(lines), ", "), kind, describeSet(want))
		}
	}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Split on the FIRST "=" so a value may itself contain one.
		eq := strings.Index(line, "=")
		if eq <= 0 {
			res.Message = line
			continue
		}
		rawKey := strings.TrimSpace(line[:eq])
		value := strings.TrimSpace(line[eq+1:])
		if rawKey == "" || strings.ContainsAny(rawKey, " \t") {
			// "some prose = with an equals" is not a metric.
			res.Message = line
			continue
		}

		name := canonicalName(rawKey, kindAliases)
		if err := contract.ValidateMetricName(name); err != nil {
			res.InvalidNames = append(res.InvalidNames, name)
			continue
		}
		// Last occurrence wins: runners may report progressively, and the final
		// value is the settled one. That applies ACROSS the two maps, which is
		// what keeps them disjoint — a runner that declares a metric
		// unmeasurable and later reports a real number has measured it, and the
		// reverse retracts the number.
		if isUnmeasurable(value) {
			res.Unmeasurable[name] = true
			delete(res.Metrics, name)
			continue
		}
		delete(res.Unmeasurable, name)
		res.Metrics[name] = value
	}
	if unregistered != "" {
		res.Message = unregistered
	}
	// An exit 1 the dynamic loader produced is a program that never started,
	// not a Fail: see loaderRefusalMessage.
	res = res.refusedByLoader(lines, "")
	// An Error measured nothing, whatever it printed on the way: a soak
	// SIGTERMed after a progress snapshot has the snapshot on stdout, and it is
	// the run so far, not a measurement. It is kept, apart, in Partial.
	return res.WithholdMeasurands()
}

// describeSet renders a kind's marker set for a message.
func describeSet(set []string) string {
	if len(set) == 0 {
		return "this kind has no skip at all"
	}
	return "expected " + strings.Join(set, " or ")
}

// isUnmeasurable recognises the reserved value. Only this exact spelling counts:
// "unknown", "none" or an empty value are ordinary values a runner might mean
// something else by, and a gate must not relax on a guess.
func isUnmeasurable(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), Unmeasurable)
}

// canonicalName maps a runner's key to its canonical form.
func canonicalName(rawKey string, kindAliases map[string]string) string {
	if canonical, ok := kindAliases[rawKey]; ok {
		return canonical
	}
	return snakeToLowerCamel(rawKey)
}

// snakeToLowerCamel converts "max_rel_error" to "maxRelError". A key that is
// already lowerCamelCase passes through unchanged, so a runner may emit either
// spelling.
func snakeToLowerCamel(s string) string {
	if !strings.ContainsAny(s, "_-") {
		return s
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '-' })
	if len(parts) == 0 {
		return s
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(parts[0]))
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		r := []rune(strings.ToLower(p))
		r[0] = unicode.ToUpper(r[0])
		b.WriteString(string(r))
	}
	return b.String()
}

// Numeric reports a metric's value as a float, which is what a threshold is
// evaluated against. Non-numeric metrics (a GPU's name, say) are legitimate
// evidence but are not comparable. A metric declared unmeasurable is not in
// Metrics at all, so it reports false here rather than a fabricated zero.
func (r Result) Numeric(name string) (float64, bool) {
	raw, ok := r.Metrics[name]
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}
