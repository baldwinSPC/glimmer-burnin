// power_swing_rocm.cc — the AMD runner image for the "power-swing" TestKind,
// selected per node via spec.runner.imagesByVendor ({vendor: amd}).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0 and uses no third-party
// source. The load, the sysfs sampler and the reporting engine live in
// soak_core_rocm.h, shared byte-for-byte with runners/thermal-soak-rocm and
// runners/gpu-burn-rocm; this file is only the kind's stdout vocabulary, its
// duty-cycle configuration and its assertions. It is a port of
// runners/power-swing/power_swing.cu and keeps that file's design: read its
// header comment for what a duty cycle catches that a sustained soak does not.
//
// The short form: the load ALTERNATES between on and off on a period
// (BURNIN_POWER_SWING_ON_SECONDS / _OFF_SECONDS), and the seconds right after
// each OFF -> ON ramp (BURNIN_POWER_SWING_RAMP_WINDOW_S) are watched for the
// worst instantaneous clock and the peak instantaneous power — where a VRM that
// cannot slew, or a PSU that sags when the board ramps, shows itself.
//
// WHAT AMD CANNOT REPORT HERE THAT NVIDIA CAN
// -------------------------------------------
// swing_new_throttle_events counts throttle-reason bits that appear during a
// ramp and were not latched before it. amdgpu's sysfs publishes no reason mask
// at all (see soak_core_rocm.h), so the engine prints it as n/a — positively
// "this part has no such register", never a fabricated zero.
//
// The clock this samples is pp_dpm_sclk's ACTIVE DPM LEVEL, not a continuous
// reading: a dip shows up as a step down the ladder, at the 250 ms sampling
// cadence. A droop shorter than one DPM transition is below what this can see.
//
// GROUP SCOPE: THE RACK START BARRIER
// ----------------------------------
// At Group scope (BURNIN_NRANKS set) every rank meets at the start barrier in
// rack_barrier.h, byte-identical with runners/power-swing's copy: once each
// rank's devices are set up and idle, the root measures every rank's clock
// against its own and releases them all at one instant on each rank's own
// clock. Every node's first OFF -> ON ramp then lands together, and the later
// ones stay on the same grid, so the rack's feed sees the SUM of the steps.
// The achieved alignment is reported (sync_barrier_skew_bound_ms), not
// claimed. A rank that cannot meet the others is an Error: it stepped nothing.
//
// PULSE MODE
// ----------
// BURNIN_POWER_SWING_MODE=pulse runs the millisecond step train in
// pulse_train_rocm.h instead: the CUDA image's pulse mode, ported, sharing its
// configuration rules, grid, verdict order and rack-alignment figures through
// the byte-identical pulse_core.h. Any other mode but soak is refused rather
// than answered with a different test reported as the one asked for.
//
// THRESHOLDLESS ON THE SWING EVIDENCE, EXACTLY AS ON NVIDIA
// ---------------------------------------------------------
// This kind gates on CORRECTNESS ONLY — a miscompare or a non-finite value in
// the SGEMM the engine still runs is a hardware verdict however the load was
// scheduled. No swing_* figure ever fails a node: nobody has observed a real
// transient on this project's hardware, so there is no calibrated floor to
// gate on, and an uncalibrated one fails healthy nodes on noise.

#include <cerrno>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <string>

#include "pulse_train_rocm.h"
#include "rack_barrier.h"
#include "ecc_gate.h"
#include "soak_core_rocm.h"

namespace {

// Device-fold direction, docs/dev/multi-device.md. The correctness and
// thermal entries are thermal-soak-rocm's; the swing_* entries follow
// power-swing's own table on NVIDIA. sustained_clock_pct stays FIRST because
// soak::run() names the fold's primaryKey from this table's first entry.
namespace devices = burnin::devices;
const std::vector<devices::FoldRule> kDeviceFold = {
    {"sustained_clock_pct", devices::Fold::Min},
    {"sustained_throughput_tflops", devices::Fold::Min},
    {"peak_temp_c", devices::Fold::Max},
    {"peak_power_w", devices::Fold::Max},
    {"miscompares", devices::Fold::Sum},
    {"nonfinite_count", devices::Fold::Sum},
    // Identical across devices by construction (one wall-clock schedule), so
    // Once; the other two are a floor (Min) and a ceiling (Max).
    {"swing_transitions", devices::Fold::Once},
    {"swing_worst_post_ramp_clock_pct", devices::Fold::Min},
    {"swing_peak_ramp_power_w", devices::Fold::Max},
};

// The stdout vocabulary: the NVIDIA power-swing image's spellings, so
// pkg/runner/parse.go's "power-swing" alias table maps both vendors onto the
// same canonical names and a fleet charts them as one series.
const soak::Keys kKeys = {
    /*markerPrefix=*/"POWER_SWING",
    /*elapsed=*/"soak_seconds=",
    /*temp=*/"peak_temp_c=",
    /*power=*/"peak_power_w=",
    /*throttle=*/"throttle_count=",
    /*iterations=*/"iterations_completed=",
    /*miscompares=*/"miscompares=",
    /*tflops=*/"sustained_throughput_tflops=",
};

// sleepUntilRealtime blocks until CLOCK_REALTIME reaches ns: the barrier's
// start is expressed on this rank's own wall clock.
void sleepUntilRealtime(long long ns) {
	timespec ts{};
	ts.tv_sec = static_cast<time_t>(ns / 1000000000LL);
	ts.tv_nsec = static_cast<long>(ns % 1000000000LL);
	while (clock_nanosleep(CLOCK_REALTIME, TIMER_ABSTIME, &ts, nullptr) == EINTR) {
	}
}

}  // namespace

static int runMain() {
	std::string cfgErr;

	// ── mode ────────────────────────────────────────────────────────────────
	// "soak" (the default) is the seconds-scale swing below; "pulse" is the
	// millisecond step train (pulse_train_rocm.h). Anything else would be a
	// different test reported as the one asked for.
	if (const char *mode = std::getenv("BURNIN_POWER_SWING_MODE");
	    mode != nullptr && *mode != '\0' && std::strcmp(mode, "soak") != 0) {
		if (std::strcmp(mode, "pulse") == 0) return pulse::run();
		return soak::errored(kKeys, std::string("BURNIN_POWER_SWING_MODE=\"") + mode +
		                                "\" is neither \"soak\" nor \"pulse\"; hardware unjudged");
	}

	// ── scope ───────────────────────────────────────────────────────────────
	// Group scope (BURNIN_NRANKS set) joins the rack start barrier. Without it
	// this is the per-node duty cycle, unchanged.
	rackbarrier::Config barrier;
	if (!rackbarrier::resolveConfig([](const char *k) { return std::getenv(k); }, &barrier, &cfgErr)) {
		return soak::errored(kKeys, "group start barrier: " + cfgErr);
	}

	// ── duty-cycle configuration ────────────────────────────────────────────
	long onSeconds = 0, offSeconds = 0, rampWindowSeconds = 0, matrixN = 0;
	if (!soak::envLong("BURNIN_POWER_SWING_ON_SECONDS", 10, &onSeconds, &cfgErr) ||
	    !soak::envLong("BURNIN_POWER_SWING_OFF_SECONDS", 10, &offSeconds, &cfgErr) ||
	    !soak::envLong("BURNIN_POWER_SWING_RAMP_WINDOW_S", 3, &rampWindowSeconds, &cfgErr) ||
	    !soak::envLong("SOAK_MATRIX_N", soak::kDefaultMatrixN, &matrixN, &cfgErr)) {
		return soak::errored(kKeys, cfgErr);
	}

	// Raise-and-warn clamps, the same ones power_swing.cu applies: a value
	// outside these bounds is a configuration slip, not a reason to refuse.
	if (onSeconds < 1) {
		soak::warn("BURNIN_POWER_SWING_ON_SECONDS raised to a 1s floor");
		onSeconds = 1;
	}
	if (offSeconds < 1) {
		soak::warn("BURNIN_POWER_SWING_OFF_SECONDS raised to a 1s floor");
		offSeconds = 1;
	}
	if (rampWindowSeconds < 1) {
		soak::warn("BURNIN_POWER_SWING_RAMP_WINDOW_S raised to a 1s floor");
		rampWindowSeconds = 1;
	}
	if (rampWindowSeconds > onSeconds) {
		soak::warn("BURNIN_POWER_SWING_RAMP_WINDOW_S clamped to the on-phase length (" +
		           std::to_string(onSeconds) +
		           "s); a ramp window longer than the on-phase itself is nonsensical");
		rampWindowSeconds = onSeconds;
	}
	if (matrixN < soak::kMinMatrixN || matrixN > soak::kMaxMatrixN) {
		soak::warn("SOAK_MATRIX_N clamped into range");
		matrixN = std::min<long>(std::max<long>(matrixN, soak::kMinMatrixN), soak::kMaxMatrixN);
	}

	// ── the duration-vs-cycle refusal ───────────────────────────────────────
	// REFUSE rather than raise, for power_swing.cu's reason: two independent
	// knobs are involved, the gap between what was asked and what the cycle
	// needs can be large, and silently running far past the requested duration
	// would run past the pod deadline the operator computed from it.
	long durationSeconds = 0;
	if (!soak::envLong("BURNIN_DURATION_SECONDS", soak::kDefaultDurationSeconds, &durationSeconds,
	                   &cfgErr)) {
		return soak::errored(kKeys, cfgErr);
	}
	const long cycleSeconds = onSeconds + offSeconds;
	const long minDurationForTwoCycles = 2 * cycleSeconds;
	if (durationSeconds < minDurationForTwoCycles) {
		char reason[320];
		std::snprintf(reason, sizeof(reason),
		              "BURNIN_DURATION_SECONDS=%ld cannot complete two full on+off cycles at "
		              "%lds on + %lds off (%lds per cycle); request at least %lds, or shorten "
		              "BURNIN_POWER_SWING_ON_SECONDS/_OFF_SECONDS",
		              durationSeconds, onSeconds, offSeconds, cycleSeconds, minDurationForTwoCycles);
		return soak::errored(kKeys, reason);
	}
	// The engine's own floor, which thermal-soak-rocm applies the same way. A
	// two-cycle minimum below it is raised, never refused: the floor is small
	// and bounded, unlike the cycle refusal above.
	if (durationSeconds < soak::kMinDurationSeconds) {
		soak::warn("BURNIN_DURATION_SECONDS raised to the " +
		           std::to_string(soak::kMinDurationSeconds) + "s floor");
		durationSeconds = soak::kMinDurationSeconds;
	}

	// Echoed before the soak so even a run killed at its pod deadline records
	// what it was going to be judged against.
	std::printf("duration_requested_s=%ld\n", durationSeconds);
	std::printf("swing_on_seconds=%ld\n", onSeconds);
	std::printf("swing_off_seconds=%ld\n", offSeconds);
	std::printf("swing_ramp_window_s=%ld\n", rampWindowSeconds);

	soak::DutyCycle duty;
	duty.onSeconds = onSeconds;
	duty.offSeconds = offSeconds;
	duty.rampWindowSeconds = rampWindowSeconds;

	// The root's listener opens NOW, before device setup, so a worker that is
	// set up first finds a backlog to wait in rather than a refused connection.
	int barrierFd = -1;
	if (barrier.enabled && barrier.rank == 0) {
		barrierFd = rackbarrier::listenOn(barrier.port, &cfgErr);
		if (barrierFd < 0) return soak::errored(kKeys, "group start barrier: " + cfgErr);
	}
	if (barrier.enabled) {
		duty.startGate = [&barrier, &barrierFd]() -> std::string {
			rackbarrier::Outcome bo;
			std::string err;
			const bool ok = barrier.rank == 0
			                    ? rackbarrier::runRoot(barrierFd, barrier, rackbarrier::realtimeNs, &bo, &err)
			                    : rackbarrier::runWorker(barrier, rackbarrier::realtimeNs, &bo, &err);
			barrierFd = -1;  // runRoot closes the listener on every path
			if (!ok) return "group start barrier: " + err;
			std::printf("sync_barrier_wait_ms=%.3f\n", bo.waitNs / 1e6);
			if (barrier.rank == 0) {
				// The group's own figures, from the one rank that measured every clock.
				std::printf("sync_barrier_ranks=%d\n", bo.ranks);
				std::printf("sync_barrier_skew_bound_ms=%.3f\n", bo.skewBoundNs / 1e6);
				std::printf("sync_barrier_clock_offset_max_ms=%.3f\n", bo.offsetMaxNs / 1e6);
			}
			std::fflush(stdout);
			sleepUntilRealtime(bo.startNs);
			return "";
		};
	}

	const soak::Measurement m =
	    soak::run(kKeys, kDeviceFold, durationSeconds, static_cast<int>(matrixN), &duty);
	// #755: the bucketed series and event log, whatever the outcome below.
	if (!devlog::process().empty()) std::fputs(devlog::process().render(devlog::kArtifactBudget).c_str(), stdout);
	if (m.fail) return soak::fail(kKeys, m.error);
	if (m.skip) return soak::skip(kKeys, m.error);
	// A device that faulted after it was measured is the runner's own Fail,
	// never an Error: an Error is retried, and the retry can pass.
	if (m.fault) return soak::fail(kKeys, m.error);
	// A fatal kernel-log line on a device this run exercised is a hardware
	// finding and outranks an Error. A watch that read nothing cannot reach here.
	if (m.xidFatalOnTest > 0) {
		return soak::fail(kKeys, std::to_string(m.xidFatalOnTest) +
		                             " fatal kernel-log event(s) on a device under test (" + m.xidFatalLabel +
		                             "); the signature table classes these as hardware damage");
	}
	if (!m.ok) return soak::errored(kKeys, m.error + "; hardware unjudged");

	// Correctness only. No swing_* gate and no temperature or clock gate: those
	// are evidence, and this kind is thresholdless on them until a real
	// transient has been observed on this project's own fleet.
	if (m.miscompares > 0) {
		return soak::fail(kKeys, std::to_string(m.miscompares) +
		                             " bitwise miscompare(s) against the reference under load across " +
		                             std::to_string(m.swingTransitions) +
		                             " duty-cycle transition(s) — silent data corruption, not a "
		                             "power-delivery finding");
	}
	if (m.nonfinite > 0) {
		return soak::fail(kKeys,
		                  std::to_string(m.nonfinite) + " non-finite value(s) in the result under load");
	}
	// Data the part could not protect, gpu-burn-rocm's rule (ecc_gate.h, #950):
	// m.eccErrors is the ue + de delta. Not a swing threshold.
	if (std::string why; eccgate::judge(m.eccKnown, m.eccErrors, eccgate::kAmdUncorrectable, &why)) {
		return soak::fail(kKeys, why);
	}
	// The same rule per block (amd_ras.h, #953): it still holds when one block
	// is unreadable and the summed counter above is therefore unknown.
	if (m.rasFail) return soak::fail(kKeys, m.rasReason);
	return soak::pass(kKeys);
}

// Line-buffered stdout and std::_Exit, for the reason thermal_soak_rocm.cc
// records (#564): a crash must not take the printed diagnosis with it, and the
// HIP runtime's teardown must not replace the exit code this runner decided.
int main() {
	std::setvbuf(stdout, nullptr, _IOLBF, 0);
	const int rc = runMain();
	std::fflush(stdout);
	std::fflush(stderr);
	std::_Exit(rc);
}
