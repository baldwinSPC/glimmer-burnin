// Command host-health is the entrypoint of the runner image for the
// "host-health" TestKind: a passive read of the host- and driver-side fault
// counters that move while every performance test still passes.
//
// It applies no load and measures no throughput. Its whole value is that a row
// being remapped, a link retraining, or a single Xid is a part on its way out
// long before any benchmark notices, so this runner is cheap enough to attach
// to every profile.
//
// Four rules govern everything below.
//
//  1. NEVER emit a zero that was not measured. A counter this runner could not
//     read is OMITTED, not reported as 0. pkg/verdict fails a threshold whose
//     metric is missing, so omission fails closed; a fabricated 0 would silently
//     satisfy acceptance and is the exact false-negative this project forbids.
//
//     There is a third case between those two, and it is not a loophole in the
//     rule but the reason the rule needs three states. Where the driver was
//     ASKED and answered "N/A" for every GPU — GB10 exposes no ECC to NVML at
//     all, since its unified LPDDR5X has on-die ECC only — the counter is
//     emitted as the reserved value `n/a` (see pkg/runner). That is the runner
//     declaring a property of the part, and it is the ONLY thing that can let a
//     profile's RequiredIfMeasurable gate be reported as not-evaluated rather
//     than failing a healthy node. A counter we could not read for any other
//     reason — no driver, a timeout, a missing column, some GPUs answering and
//     others not — is still OMITTED: "there is nothing here to measure" and "we
//     could not look" are different claims, and only the first is ours to make.
//
//  2. NEVER skip. Host health applies to every node, so exit 2 is unreachable
//     here (see exitNotApplicable). A node whose counters cannot be read is
//     UNJUDGED, not "not applicable": that is exit 3 (Error), which the operator
//     keeps distinct from Fail.
//
//     "Unreachable" is a claim about what run() RETURNS, and the PROCESS can
//     exit 2 without it: that is what the Go runtime does for an unrecovered
//     panic, and for every runtime fatal error — out of memory, concurrent map
//     write, stack exhaustion — which no deferred recover can intercept. This
//     runner is where that was caught (#103), precisely because it is the one
//     that claims never to skip; on a runner with a legitimate exit 2 the same
//     crash is indistinguishable from a real one. The VERDICT for it is fixed in
//     pkg/runner, which honours exit 2 as Skip only when the runner also PRINTS
//     a _SKIP declaration. This runner prints none, by design, so a crash of it
//     is recorded Error and the hardware is left unjudged rather than certified
//     out of scope. Do not add a marker here.
//
//  3. Degrade per probe, not as a whole. Every probe is independent and optional;
//     the runner emits whatever subset of counters this host actually exposes.
//     That is also what keeps it vendor-neutral — the NVML probe contributing
//     nothing on a non-NVIDIA node is a normal outcome, not an error.
//
//  4. SAY WHERE YOU DIED. #105 made a crash REPORT correctly; #112 is the one
//     that was never diagnosed, and it could not be, because every metric was
//     buffered and written in a single block at the end — so a runner that died
//     produced completely empty stdout. Two things address that and they cover
//     different failures. A panic is recovered in run(), which converts it into
//     this runner's own contract (exit 3, a HOST_HEALTH_ERROR line naming the
//     stage, and a hostHealthPanic metric) and flushes the evidence gathered
//     before it. A runtime fatal error and the kernel OOM killer cannot be
//     recovered by anything, so the only thing that survives one is output
//     ALREADY ON THE WIRE: that is what the stage breadcrumbs are, streamed
//     straight through as each stage is entered. A new stage in run() gets a
//     breadcrumb, or the gap it leaves is exactly where the next unexplained
//     crash will hide.
//
// The runner contract is exit code plus key=value lines on stdout. Metrics are
// printed BEFORE the verdict line, so a failing run still yields its evidence.
//
// Dependencies: the standard library ONLY. The image build compiles this
// directory as a throwaway module (the publish workflow's build context is the
// runner directory, which cannot see the repository's go.mod), so a non-stdlib
// import in a non-test file breaks the image build. Test files are free to
// import the repository's packages — they are removed before the image build,
// and metricnames_test.go uses pkg/contract and pkg/runner to prove that every
// key emitted here parses into a legal canonical metric name.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Exit codes are the runner contract.
const (
	exitPass = 0
	exitFail = 1
	// exitNotApplicable is declared for completeness and is deliberately never
	// returned. Every node has host health; "we could not look" is exitError.
	exitNotApplicable = 2
	exitError         = 3
)

// emissionVersion identifies the shape of the metric set below. A consumer
// charting these counters over months needs to know when the set changed;
// bump it whenever a metric's MEANING changes (adding a new key does not).
//
// "2" is the first emission in which xid_count and kernel_hw_errors are OMITTED
// when the scan that would have measured them failed, rather than published as a
// zero (#112). That is a change of MEANING and not an added key: a consumer
// charting xidEvents across the boundary sees gaps appear where it previously
// saw zeroes, and the gaps are the honest reading. It is also what makes this
// metric worth registering at all — hostHealthVersion is how a stored result
// says which behaviour produced it, and it can only do that if it moves.
// "3" stops counting the boot-time "pcieport ...: AER: enabled with IRQ N"
// lines as hardware errors (#551). kernelHwErrors and its preexisting twin
// read LOWER from this version on, on every node, with no change in the
// hardware: a consumer charting them sees a step down at the boundary.
const emissionVersion = "3"

// Defaults. The window is the interval over which event counters are differenced.
const (
	defaultWindowSeconds = 15
	// maxWindowSeconds caps BURNIN_DURATION_SECONDS. The reconciler defaults an
	// unset duration to 600s, and a passive counter read has no business
	// occupying ten minutes of a node's burn-in: this runner is meant to finish
	// in well under a minute so a profile can afford to run it everywhere.
	maxWindowSeconds = 30
	// maxTotalSeconds is the runner's own deadline. It exists so a wedged probe
	// (an unresponsive driver makes nvidia-smi hang, which is itself a symptom)
	// cannot turn into a pod killed at its activeDeadlineSeconds — that would
	// destroy the evidence and be reported as an infrastructure Error.
	maxTotalSeconds = 55
	// probeTimeoutSeconds bounds one external command.
	probeTimeoutSeconds = 8
	// closingReserveSeconds is held back from the observation window so the
	// second sample and the printing always fit inside maxTotalSeconds.
	closingReserveSeconds = 15
)

// gatedKeys are the counters this runner decides pass/fail on. Each is gated at
// zero, which is what makes the runner's own exit code agree with the profile
// thresholds it is written for (each `Equal 0`).
//
// The row remapper is gated on its two ACTIONABLE states, a remap that FAILED
// and one that is PENDING (a reset is needed to complete it), and not on the
// lifetime count. A correctable remap is the repair mechanism doing its job, and
// a node that once had one would otherwise fail every periodic re-verification
// forever (#623). The lifetime count, `rows_remapped`, is still emitted as
// evidence; how many historical remaps a given part model tolerates is policy,
// so it is a threshold in the BurnInTest rather than a fail baked into the image.
//
// edac_ue_delta is gated too. A new uncorrected host memory error is a fault on
// any reading of the word — the same judgement ecc_errors makes for device
// memory — and on a node without EDAC the key is simply absent, so it neither
// condemns nor passes a node on its own.
//
// Everything else this runner prints is EVIDENCE: real, worth storing, and
// available to a stricter profile as a threshold, but not something the runner
// condemns a node for on its own. Where that line falls is a policy decision,
// and policy belongs in the BurnInTest, not baked into an image a fleet pins.
var gatedKeys = []string{
	keyXidCount,
	keyAMDGPUFatalCount,
	keyECCErrors,
	keyRowsRemappedFailure,
	keyRowsRemappedPending,
	keyPCIeReplayCount,
	keyNICLinkDown,
	keyEDACUeDelta,
	// AMD window counters (amdras.go): new uncorrectable or deferred RAS
	// errors, new retired pages, a card at its bad-page threshold, and a PCIe
	// link narrower than the device's maximum.
	keyAMDRASUncorrectedWindow,
	keyAMDRASDeferredWindow,
	keyAMDBadPagesWindow,
	keyAMDBadPagesOverThreshold,
	keyPCIeLinkWidthDeficit,
	// NVMe SMART (nvmehealth.go): a drive raising a critical warning, or
	// recording a media error while host-health watched.
	keyNVMeCriticalWarning,
	keyNVMeMediaErrorsDelta,
}

// Runner-side metric keys. These are the runner's own spelling; pkg/runner maps
// them to canonical names (xid_count -> xidEvents, and so on). They are
// constants so the gating list above cannot drift from what the probes emit.
const (
	keyXidCount = "xid_count"
	// Classified kernel-log signatures (pkg/kernsig, via zz_kernsig.go). The Xid one is evidence:
	// xid_count already gates every Xid. The amdgpu one gates, because the
	// amdgpu path had no gated counter for a ring timeout or a RAS fault.
	keyXidFatalCount    = "xid_fatal_count"
	keyAMDGPUFatalCount = "amdgpu_fatal_count"
	keyECCErrors        = "ecc_errors"
	keyRowsRemapped     = "rows_remapped"
	// The two actionable row-remap states. Emitted under their own names so they
	// can be gated without gating the lifetime total.
	keyRowsRemappedFailure = "remapped_rows_failure"
	keyRowsRemappedPending = "remapped_rows_pending"
	keyPCIeReplayCount     = "pcie_replay_count"
	keyNICLinkDown         = "nic_link_down"
)

// unmeasurableValue is the runner contract's reserved metric value: this
// hardware cannot produce this measurement at all. It must stay in step with
// pkg/runner.Unmeasurable, which is asserted by a test — the runner's non-test
// sources are standard-library-only, so it cannot import the constant.
const unmeasurableValue = "n/a"

func main() {
	cfg := configFromEnv(time.Now())
	if wc := watchConfigFromEnv(); wc.enabled {
		// Run-scoped watch (#717): no deadline of its own — the operator ends
		// it, after reading it, when the run ends. See watch.go.
		cfg.deadline = time.Time{}
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
		os.Exit(watch(cfg, wc, os.Stdout, func() bool {
			select {
			case <-sig:
				return true
			default:
				return false
			}
		}))
	}
	os.Exit(run(cfg, os.Stdout))
}

// config is everything the probes need. It is a struct rather than a pile of
// globals so the whole runner can be exercised in a unit test against a fake
// sysfs tree, a fake kernel log and a fake nvidia-smi.
type config struct {
	// window is the interval over which event counters are differenced.
	window time.Duration
	// deadline bounds the entire run. Zero means unbounded (tests).
	deadline time.Time

	// agentSocket is the node agent's socket. When something is there the
	// kernel log and the NVMe SMART log are read through the agent and
	// nothing else (agentlog.go, agentnvme.go).
	agentSocket  string
	kmsgPath     string
	kernLogPaths []string
	sysfsRoot    string
	cmdlinePath  string // the kernel command line, for pci=noaer
	nvidiaSMI    string
	probeTimeout time.Duration

	// devRoot is where the NVMe controllers' device nodes are ("" is /dev),
	// and readSmartLog fetches one's SMART log (nil is the ioctl). Both are
	// injectable so tests never open a device.
	devRoot      string
	readSmartLog func(devPath string) ([]byte, error)

	// acceleratorModes is the profile's BURNIN_ACCELERATOR_MODES: which MIG,
	// CC, virtualisation and partition modes it accepts. Empty means the
	// whole-device defaults; see accelmodes.go.
	acceleratorModes string

	// run executes an external command. Injectable so tests never fork.
	run commandRunner
	// now and sleep are injectable for the same reason.
	now   func() time.Time
	sleep func(time.Duration)
}

func configFromEnv(start time.Time) config {
	cfg := config{
		window:       time.Duration(clampWindowSeconds(envInt("BURNIN_DURATION_SECONDS", 0))) * time.Second,
		deadline:     start.Add(maxTotalSeconds * time.Second),
		agentSocket:  envOr(envNodeAgentSocket, defaultNodeAgentSocket),
		kmsgPath:     envOr("BURNIN_KMSG_PATH", "/dev/kmsg"),
		kernLogPaths: splitPaths(envOr("BURNIN_KERN_LOG_PATHS", "/var/log/kern.log:/var/log/messages:/var/log/syslog")),
		sysfsRoot:    envOr("BURNIN_SYSFS_ROOT", "/sys"),
		cmdlinePath:  envOr("BURNIN_CMDLINE_PATH", "/proc/cmdline"),
		nvidiaSMI:    envOr("BURNIN_NVIDIA_SMI", "nvidia-smi"),
		probeTimeout: probeTimeoutSeconds * time.Second,
		run:          execRunner,
		now:          time.Now,
		sleep:        time.Sleep,

		acceleratorModes: os.Getenv(envAcceleratorModes),
	}
	return cfg
}

// clampWindowSeconds turns the pod's BURNIN_DURATION_SECONDS into an
// observation window. The duration is honoured as an upper bound the caller
// asked for, never as a floor: this runner is passive, and a profile that asked
// for a ten-minute compute soak did not thereby ask to stare at sysfs for ten
// minutes.
func clampWindowSeconds(requested int) int {
	if requested <= 0 {
		return defaultWindowSeconds
	}
	if requested > maxWindowSeconds {
		return maxWindowSeconds
	}
	return requested
}

// run performs the whole test and returns the exit code. Output is written to w
// in contract order: every stage breadcrumb and metric first, then the single
// verdict line.
func run(cfg config, w io.Writer) (code int) {
	out := newEmitter()
	st := stager{w: w}
	start := cfg.now()

	// A crash is recorded as a crash, not as a verdict about the node.
	//
	// A Go panic exits 2 — the skip code — and pkg/runner now calls an
	// undeclared exit 2 an Error, so the phase was already right. What was
	// missing is the reason: the stored result carried the last line of a stack
	// trace and nothing saying the runner died. Recovering here makes this
	// runner say it itself, in its own contract (exit 3, HOST_HEALTH_ERROR),
	// and — the part that matters most — it FLUSHES the evidence gathered
	// before the crash, which the old all-at-the-end write threw away.
	//
	// It cannot catch a runtime FATAL error (out of memory, concurrent map
	// write, stack exhaustion); nothing in Go can. Those are what the stage
	// breadcrumbs below are for.
	written := false
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		code = exitError
		out.set(keyPanic, panicSummary(v))
		if !written {
			out.writeTo(w)
		}
		// The stack goes to STDERR, and before the marker. Stdout is one
		// key=value or marker per line, and pkg/runner takes Result.Message
		// from the LAST non-key=value stdout line, so a trace there would
		// overwrite the explanation with a bare stack frame — the unreadable
		// record #112 was filed about. The container log still merges both.
		fmt.Fprintf(os.Stderr, "%s\n", debug.Stack())
		fmt.Fprintf(w, "HOST_HEALTH_ERROR: the runner panicked during stage %q and did not finish (%s) — "+
			"this node is UNJUDGED for host health, not healthy and not out of scope\n", sanitize(st.last), sanitize(panicSummary(v)))
	}()

	st.reached(stageStart)
	out.set("host_health_version", emissionVersion)
	// Reserve the position; the value is overwritten below with the window that
	// was actually observed.
	out.setInt("observation_window_s", int64(cfg.window/time.Second))

	// The kernel log is opened FIRST so the window it observes encloses every
	// other probe: a Xid logged while nvidia-smi is running must land inside
	// the window, not in the gap before it.
	st.reached(stageKernlogBaseline)
	klog := newKernelLogProbe(cfg)
	klog.baseline()

	st.reached(stageProbeFirst)
	nvmeAgent := useAgentForNVMe(&cfg)
	nvme0 := probeNVMe(cfg)
	gpu0 := probeGPU(cfg)
	aer0 := probeAER(cfg.sysfsRoot)
	nic0 := probeNIC(cfg.sysfsRoot)
	nh0 := probeNICHealth(cfg.sysfsRoot)
	dl0 := probeDevlink(devlinkExchange)
	amd0 := probeAMD(cfg.sysfsRoot)
	edac0 := probeEDAC(cfg.sysfsRoot)
	ras0 := probeAMDRAS(cfg.sysfsRoot)
	fence0 := probeFenceInfo(cfg.sysfsRoot)

	st.reached(stageProbeModes)
	modes := probeModes(cfg)

	// The window that was actually observed, which is not always the one that
	// was asked for: the runner's own deadline can cut it short, and every
	// windowed counter below is a rate over THIS interval.
	st.reached(stageWindow)
	out.setInt("observation_window_s", int64(cfg.sleepWindow().Round(time.Second)/time.Second))

	st.reached(stageProbeSecond)
	nvme1 := probeNVMe(cfg)
	gpu1 := probeGPU(cfg)
	aer1 := probeAER(cfg.sysfsRoot)
	aer1.noAER = kernelDisabledAER(cfg.cmdlinePath)
	nic1 := probeNIC(cfg.sysfsRoot)
	nh1 := probeNICHealth(cfg.sysfsRoot)
	dl1 := probeDevlink(devlinkExchange)
	amd1 := probeAMD(cfg.sysfsRoot)
	edac1 := probeEDAC(cfg.sysfsRoot)
	ras1 := probeAMDRAS(cfg.sysfsRoot)
	fence1 := probeFenceInfo(cfg.sysfsRoot)

	st.reached(stageKernlogCollect)
	klog.collect()

	st.reached(stageEmit)
	// Whether this node positively has no NVIDIA hardware decides two things:
	// Xid counts are `n/a` rather than 0, and an AMD display-class APU is the
	// accelerator rather than an integrated GPU beside one (amdwindow.go).
	noNVIDIA, nvidiaAbsent := nvidiaAbsence(cfg.sysfsRoot, gpu0, gpu1)
	klog.noNVIDIA = noNVIDIA
	nvidiaOnBus := nvidiaPCIGPUs(cfg.sysfsRoot)
	amd0 = promoteAPUs(amd0, cfg.sysfsRoot, nvidiaOnBus > 0, nvidiaAbsent)
	amd1 = promoteAPUs(amd1, cfg.sysfsRoot, nvidiaOnBus > 0, nvidiaAbsent)
	klog.emit(out)
	emitGPU(out, gpu0, gpu1)
	emitNVIDIAPresence(out, nvidiaOnBus, gpu1)
	emitAMD(out, amd0, amd1)
	emitAMDRAS(out, ras0, ras1)
	emitFenceInfo(out, fence0, fence1)
	emitAER(out, aer0, aer1)
	emitNIC(out, nic0, nic1)
	emitFabricCounters(out, nic0, nic1)
	emitNICHealth(out, nh0, nh1)
	emitDevlink(out, dl0, dl1)
	reconcilePCIeReplay(out, gpu0, gpu1, aer0, aer1)
	emitEDAC(out.set, edac0, edac1)
	emitNVMe(out, nvme0, nvme1)
	emitAgentNVMe(out, nvmeAgent)
	emitModes(out, modes)

	out.set("elapsed_s", strconv.FormatFloat(cfg.now().Sub(start).Seconds(), 'f', 1, 64))

	// The verdict is computed before anything is written, but written last: the
	// metrics are the evidence for it and must survive a truncated log.
	code, verdict := decide(out)
	code, verdict = applyExpectedAccelerators(out, code, verdict)
	code, verdict = refuseUndeclaredModes(out, code, verdict, modes, cfg.acceleratorModes)
	out.set("node_ready", strconv.FormatBool(code == exitPass))

	st.reached(stageDone)
	out.writeTo(w)
	written = true
	fmt.Fprintln(w, sanitize(verdict))
	return code
}

// ---------------------------------------------------------------------------
// stage breadcrumbs
// ---------------------------------------------------------------------------

// The stages this runner passes through, streamed to stdout as each is entered.
//
// THIS IS THE ONLY THING THAT SURVIVES A HARD KILL. Every other metric is
// buffered in the emitter and written in one block at the end, so a runner that
// is OOM-killed, SIGKILLed, or brought down by a Go runtime fatal error produced
// stdout that was completely EMPTY — no metrics, no verdict line, nothing saying
// which of a dozen probes it was inside. That is why #112 could not be
// diagnosed: the evidence was never written.
//
// A breadcrumb is a metric rather than a log line because it has to reach the
// STORED result. pkg/runner is last-occurrence-wins, so the value the operator
// records is the furthest stage reached, and it lands in TestResult.Metrics and
// in the delivered envelope where it outlives the pod and its logs. Emitting the
// same key repeatedly is the same mechanism checkpointing already relies on.
const (
	stageStart           = "start"
	stageKernlogBaseline = "kernlog-baseline"
	stageProbeFirst      = "probe-first"
	stageProbeModes      = "probe-modes"
	stageWindow          = "observation-window"
	stageProbeSecond     = "probe-second"
	stageKernlogCollect  = "kernlog-collect"
	stageEmit            = "emit"
	stageDone            = "done"
)

// keyStage and keyPanic are runner-side keys; pkg/runner normalises them to
// hostHealthStage and hostHealthPanic, both registered as Evidence because their
// values are labels rather than numbers.
const (
	keyStage = "host_health_stage"
	keyPanic = "host_health_panic"
)

// stager writes a breadcrumb the instant a stage is entered, straight through to
// w rather than into the emitter. Buffering it would defeat the entire point.
type stager struct {
	w    io.Writer
	last string
}

func (s *stager) reached(stage string) {
	s.last = stage
	fmt.Fprintf(s.w, "%s=%s\n", keyStage, stage)
}

// panicSummary renders a recovered value as ONE line fit for a metric value.
//
// One line because a metric value cannot contain a newline, and a summary rather
// than the stack because this is the part that has to survive into status where
// a human will read it next to the node's name.
func panicSummary(v any) string {
	s := strings.TrimSpace(fmt.Sprintf("panic: %v", v))
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > 180 {
		s = s[:180] + "…"
	}
	return s
}

// sleepWindow waits out the observation window without ever crossing the
// runner's own deadline, and reports how long it actually waited.
func (c config) sleepWindow() time.Duration {
	d := c.window
	if !c.deadline.IsZero() {
		if budget := c.deadline.Sub(c.now()) - closingReserveSeconds*time.Second; budget < d {
			d = budget
		}
	}
	if d <= 0 {
		return 0
	}
	c.sleep(d)
	return d
}

// decide applies the gate. It returns the exit code and the single verdict line.
func decide(out *emitter) (int, string) {
	var measured, unmeasurable, faults []string
	for _, k := range gatedKeys {
		raw, ok := out.get(k)
		if !ok {
			continue // not measured on this host — omitted, so it fails closed upstream
		}
		if raw == unmeasurableValue {
			// A DECLARATION, not a measurement. It cannot pass the node on its
			// own and it cannot fail it either; what it means for acceptance is
			// the profile's call, made by pkg/verdict against the threshold's
			// Applicability. Counting it as measured here would let a part with
			// no ECC hardware satisfy this runner's own gate on nothing.
			unmeasurable = append(unmeasurable, k)
			continue
		}
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			continue
		}
		measured = append(measured, k)
		if n > 0 {
			faults = append(faults, k+"="+raw)
		}
	}

	if len(measured) == 0 {
		// Not a hardware verdict: we could not look. Error, never Fail, and
		// never Skip — host health applies to every node.
		msg := "HOST_HEALTH_ERROR: no host-health counter could be read on this node " +
			"(no NVML, no amdgpu RAS, no readable kernel log, no PCIe AER, no NIC link counters, no EDAC, no NVMe SMART log) " +
			"— the node is unjudged, not healthy"
		if len(unmeasurable) > 0 {
			msg += "; unmeasurable on this hardware: " + strings.Join(unmeasurable, ", ")
		}
		if len(out.unjudged) > 0 {
			msg += "; " + strings.Join(out.unjudged, "; ")
		}
		return exitError, msg
	}
	if len(faults) > 0 {
		return exitFail, "HOST_HEALTH_FAULT: " + strings.Join(faults, " ")
	}
	if len(out.unjudged) > 0 {
		// A measured fault above still wins: it is a real finding. But nothing
		// measured on the REST of the node may pass it while part of what it
		// carries could not be looked at.
		return exitError, "HOST_HEALTH_ERROR: " + strings.Join(out.unjudged, "; ") +
			" — the node is unjudged, not healthy"
	}
	return exitPass, "HOST_HEALTH_OK"
}

// applyExpectedAccelerators fails a node that is known to carry accelerators
// (BURNIN_EXPECTED_ACCELERATORS, from its fingerprint) when fewer answered. This
// runner never skips, so a node whose GPUs left the bus used to pass on the
// counters of the ones that remained, or on none of them. A Fail outranks an
// Error: a missing device is a fact about the node, and "we could not read a
// counter" is not. Unset means unknown and changes nothing. One case is not a
// missing device (#1233): a pod allocated no accelerator that sees none while
// the PCI bus lists them all, which is refused as NotAllocated (Error).
func applyExpectedAccelerators(out *emitter, code int, verdict string) (int, string) {
	visible := 0
	for _, k := range []string{"devices_visible", "amd_gpus"} {
		if raw, ok := out.get(k); ok {
			if n, err := strconv.Atoi(raw); err == nil && n > visible {
				visible = n
			}
		}
	}
	// A pod with NO accelerator allocation that sees none may simply not have
	// been given them: under a device plugin or CDI with runc as the default
	// runtime, a pod that requests no GPU gets no driver and no device nodes
	// (#1233). That is not missing hardware, so when the PCI bus still shows
	// the GPUs, the bus count stands in for what is visible. A bus showing
	// fewer than expected is still ExpectedHardwareAbsent; a bus showing all
	// of them leaves the node unjudged (Error), never passed.
	refused := 0
	if visible == 0 && !podAllocatedAccelerators("nvidia.com/gpu", "amd.com/gpu") {
		if raw, ok := out.get("nvidia_pci_gpus"); ok {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				visible, refused = n, n
			}
		}
	}
	msg, err := acceleratorShortfallFromEnv(visible, "nvidia.com/gpu", "amd.com/gpu")
	if err != nil {
		if code == exitFail {
			return code, verdict
		}
		return exitError, "HOST_HEALTH_ERROR: " + err.Error()
	}
	if msg == "" && refused > 0 && code != exitFail {
		if code == exitPass {
			// Unreachable today (emitNVIDIAPresence unjudges this node), and
			// kept so that a pass can never be what this branch returns.
			verdict = "HOST_HEALTH_ERROR"
		}
		return exitError, verdict + "; " + unallocatedRefusal(refused)
	}
	if msg == "" {
		return code, verdict
	}
	if code == exitFail {
		return exitFail, verdict + " " + msg
	}
	return exitFail, "HOST_HEALTH_FAULT: " + msg
}

// podAllocatedAccelerators reports whether this pod was given any accelerator:
// a positive limit on one of names in BURNIN_RESOURCE_LIMITS, or any DRA claim
// at all (BURNIN_RESOURCE_CLAIMS set). A claim is counted as an allocation
// without being read, so the refusal below can only ever apply to a pod that
// asked for nothing.
func podAllocatedAccelerators(names ...string) bool {
	if _, set := os.LookupEnv(resourceClaimsEnv); set {
		return true
	}
	limits, _ := os.LookupEnv("BURNIN_RESOURCE_LIMITS")
	for _, item := range strings.Split(limits, ",") {
		name, qty, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			continue
		}
		for _, want := range names {
			if name == want {
				if n, err := strconv.Atoi(qty); err == nil && n > 0 {
					return true
				}
			}
		}
	}
	return false
}

// unallocatedRefusal explains a node whose GPUs are on the PCI bus but were
// not given to this pod.
func unallocatedRefusal(onBus int) string {
	return fmt.Sprintf("NotAllocated: the node is known to carry accelerators (BURNIN_EXPECTED_ACCELERATORS) and %d "+
		"NVIDIA GPU(s) are on its PCI bus, but this pod requested none (no accelerator in BURNIN_RESOURCE_LIMITS, "+
		"no resource claims) and the container runtime exposed none to it — the GPUs were not looked at, so the "+
		"node is unjudged, not healthy and not missing hardware; give the test the node's GPUs in "+
		"resources.limits (for example nvidia.com/gpu) or run it where the default runtime injects them", onBus)
}

// refuseUndeclaredModes turns an observed accelerator mode the profile did not
// declare into a refusal to judge the node.
//
// Only a PASS is converted. A measured fault still wins: a node with an
// uncorrected ECC error has failed whatever mode it is in, and that fact is not
// erased by also being in the wrong mode; an Error is already unjudged and
// keeps its own explanation. A pass becomes exit 3, because
// a pass recorded under MIG, a vGPU, CC or a partition the profile was not
// written for certifies something nobody asked about. A malformed declaration
// is the same exit for the same reason: a profile whose policy cannot be read
// has no policy to certify against.
func refuseUndeclaredModes(out *emitter, code int, verdict string, modes modeSample, declared string) (int, string) {
	policy, err := parseModePolicy(declared)
	if err != nil {
		if code != exitPass {
			return code, verdict
		}
		return exitError, "HOST_HEALTH_ERROR: " + err.Error() + " — the node is unjudged, not healthy"
	}
	undeclared := undeclaredModes(modes, policy)
	if len(undeclared) == 0 {
		return code, verdict
	}
	out.set(keyModesUndeclared, strings.Join(undeclared, ","))
	if code != exitPass {
		return code, verdict
	}
	return exitError, "HOST_HEALTH_ERROR: accelerator mode not declared by the profile: " +
		strings.Join(undeclared, ", ") + " — in this mode a runner does not see the whole device, so the node " +
		"is NOT CERTIFIED; declare the mode in " + envAcceleratorModes + " if this profile is meant for it, " +
		"or return the node to its whole-device mode"
}

// ---------------------------------------------------------------------------
// emitter
// ---------------------------------------------------------------------------

// emitter collects key=value metrics in insertion order.
//
// Deterministic order matters more than it looks: these lines are what a human
// reads out of `kubectl logs` when a node is condemned, and two runs of the
// same runner on the same node should diff cleanly.
type emitter struct {
	order []string
	vals  map[string]string
	// unjudged records reasons this node could not be judged at all, as opposed
	// to a counter simply missing. A non-empty list turns an otherwise clean
	// verdict into Error: the node is not healthy, it is unknown.
	unjudged []string
}

// unjudge records why the node cannot be given a clean bill of health.
func (e *emitter) unjudge(reason string) { e.unjudged = append(e.unjudged, reason) }

func newEmitter() *emitter {
	return &emitter{vals: map[string]string{}}
}

// set records a metric. Re-setting a key overwrites it in place; the parser is
// last-occurrence-wins, so keeping the position stable keeps the printed order
// and the parsed result telling the same story.
func (e *emitter) set(key, value string) {
	if _, seen := e.vals[key]; !seen {
		e.order = append(e.order, key)
	}
	// flatten, not sanitize: the source details carry their remedy at the
	// end, and a length cap would cut exactly that off.
	e.vals[key] = flatten(value)
}

func (e *emitter) setInt(key string, v int64) { e.set(key, strconv.FormatInt(v, 10)) }

// setIntIf records a counter only when it was actually measured. This is rule 1
// of the package comment in one function: `ok` false means the counter is
// omitted, never zeroed.
func (e *emitter) setIntIf(key string, v int64, ok bool) {
	if ok {
		e.setInt(key, v)
	}
}

// setCounter records a counter according to what the driver actually said,
// which is rule 1's third case. Measured counters get their number; a counter
// the hardware has no way to produce gets the sentinel, which is a claim about
// the part rather than about this run; a counter we simply could not read is
// omitted and fails closed upstream.
func (e *emitter) setCounter(key string, v int64, state counterState) {
	switch state {
	case counterOK:
		e.setInt(key, v)
	case counterUnmeasurable:
		e.set(key, unmeasurableValue)
	}
}

func (e *emitter) get(key string) (string, bool) {
	v, ok := e.vals[key]
	return v, ok
}

func (e *emitter) writeTo(w io.Writer) {
	for _, k := range e.order {
		fmt.Fprintf(w, "%s=%s\n", k, e.vals[k])
	}
}

// ---------------------------------------------------------------------------
// small helpers
// ---------------------------------------------------------------------------

type commandRunner func(ctx context.Context, name string, args []string) (string, error)

func splitPaths(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ":") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// delta differences a monotonic counter across the window. It reports ok only
// when BOTH samples were taken, and clamps a decrease to zero: a counter that
// went backwards was reset (driver reload, device rebind), which is not
// evidence of negative faults.
func delta(before, after int64, beforeOK, afterOK bool) (int64, bool) {
	if !beforeOK || !afterOK {
		return 0, false
	}
	if after < before {
		return 0, true
	}
	return after - before, true
}
