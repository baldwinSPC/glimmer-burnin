// power_swing.cu — the "power-swing" TestKind.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0 and uses no third-party
// source. The load generator, the NVML sampler and the reporting engine live in
// soak_core.cuh, shared byte-for-byte with runners/thermal-soak and
// runners/gpu-burn; this file is only the kind's stdout vocabulary, its duty
// cycle and its assertions.
//
// WHAT THIS CATCHES THAT thermal-soak DOES NOT
// ----------------------------------------------
// thermal-soak holds a SUSTAINED load and catches a cooling fault: the die, the
// heatsink and the chassis all reach their steady state and the part either
// holds its clock and stays out of protective throttling or it does not. What
// that tells you nothing about is a power-delivery TRANSIENT — a VRM that
// cannot slew fast enough to keep up with a sudden load step, or a PSU that
// sags for a few hundred milliseconds when several GPUs ramp together. A rail
// that droops for 200ms and recovers never shows up in a metric averaged, or
// even sampled at its worst, over a multi-minute sustained window; it shows up
// only in the instant right after the load changes.
//
// So this kind does the opposite of holding load: it ALTERNATES the load on a
// period (BURNIN_POWER_SWING_ON_SECONDS / _OFF_SECONDS) and watches what
// happens in the seconds right after each OFF -> ON transition
// (BURNIN_POWER_SWING_RAMP_WINDOW_S) — the worst instantaneous SM clock seen in
// that window, the peak instantaneous power, and any throttle-reason bit that
// appears during the ramp that was not already latched during the steady OFF
// phase before it. A VRM or PSU that cannot keep up shows up as a clock dip or
// a fresh throttle reason concentrated in that narrow post-ramp window, which a
// sustained soak's own sampling cadence is not aimed at catching.
//
// WHAT THIS DOES NOT ASSERT — DELIBERATELY THRESHOLDLESS ON THE SWING EVIDENCE
// ------------------------------------------------------------------------------
// This kind gates on CORRECTNESS ONLY: a miscompare or a non-finite value in
// the GEMM this engine still runs (identical to thermal-soak's and gpu-burn's)
// is a real hardware verdict regardless of how the load was scheduled, and
// fails the node exactly as those two kinds do. It does NOT fail on
// throttleEvents, and it does NOT fail on any swing_* field — those are
// evidence, always reported, never gating. The issue this kind was filed
// against says so explicitly: "Thresholdless until measured on the fleet."
// Nobody has yet watched a real VRM/PSU transient on this project's own
// hardware, so there is no calibrated floor for swingWorstPostRampClockPct or
// ceiling for swingPeakRampPowerW to gate on — publishing an uncalibrated one
// would fail healthy nodes on noise or pass a genuine transient on a floor set
// too low, which is exactly the trap CLAUDE.md's threshold-authoring rules
// exist to prevent. Once a fleet has run this and a real transient has been
// observed and characterised, a future revision can propose a threshold from
// measured data — see thermal_soak.cu's own kDefaultMinClockPct comment for
// what that derivation should look like.

// Pulse mode (BURNIN_POWER_SWING_MODE=pulse): synchronised millisecond load
// steps on every device, judged on the faults a step provokes. Its own engine;
// see pulse_train.cuh's header comment.
#include "ecc_gate.h"
#include "pulse_train.cuh"

#include "rack_barrier.h"
#include "soak_core.cuh"
#include "sync_schedule.h"

#include <ctime>

namespace {

// Device-fold direction, docs/dev/multi-device.md. This kind still runs the
// same GEMM+verify load thermal-soak and gpu-burn do, so the correctness and
// thermal/clock fold entries are carried over unchanged; the four swing_*
// entries are new. sustained_clock_pct is listed FIRST for the same reason
// thermal-soak lists it first: soak::run() names the primaryKey passed to
// devices::fold() from this table's first entry, which is what
// worstDeviceIndex/worstDevicePciBusId end up naming.
namespace devices = burnin::devices;
const std::vector<devices::FoldRule> kDeviceFold = {
    {"sustained_clock_pct", devices::Fold::Min},
    {"sustained_throughput_tflops", devices::Fold::Min},
    {"peak_temp_c", devices::Fold::Max},
    {"peak_power_w", devices::Fold::Max},
    {"throttle_count", devices::Fold::Sum},
    {"miscompares", devices::Fold::Sum},
    {"nonfinite_count", devices::Fold::Sum},
    // ecc_errors is a per-window delta: Sum across devices and across windows
    // — see thermal_soak.cu's identical comment.
    {"ecc_errors", devices::Fold::Sum},
    {"ecc_corrected", devices::Fold::Sum},
    {"ecc_uncorrected", devices::Fold::Sum},
    // The duty-cycle evidence. swing_transitions is identical across devices
    // by construction (every device follows the same wall-clock schedule), so
    // it folds Once; the other three follow pkg/contract's Aggregation for
    // their registered names — Min for a floor, Max for a ceiling, Sum for a
    // per-window count.
    {"swing_transitions", devices::Fold::Once},
    {"swing_worst_post_ramp_clock_pct", devices::Fold::Min},
    {"swing_peak_ramp_power_w", devices::Fold::Max},
    {"swing_new_throttle_events", devices::Fold::Sum},
    // Rack synchronisation (#686). Every device on a node follows the same
    // schedule, so the step count folds Once; the lateness folds to the WORST
    // device, mean included — a node is as well aligned as its laggard.
    {"sync_steps", devices::Fold::Once},
    {"sync_step_lag_max_ms", devices::Fold::Max},
    {"sync_step_lag_mean_ms", devices::Fold::Max},
};

long long wallNowNs() {
  timespec ts{};
  clock_gettime(CLOCK_REALTIME, &ts);
  return static_cast<long long>(ts.tv_sec) * 1000000000LL + ts.tv_nsec;
}

// How long before the shared start the runner wakes to bring its devices up.
// Device setup (context, allocation, reference GEMM) has to be done before the
// first edge; a device that is ready early simply sits OFF until it.
constexpr long long kSyncWakeHeadroomNs = 15LL * 1000000000LL;

// The stdout vocabulary for this kind. Deliberately the same spellings
// thermal-soak uses for the fields the two kinds share (same engine, same
// measurands) — pkg/runner/parse.go's "power-swing" alias table maps them the
// same way "thermal-soak"'s does, kept as a SEPARATE table because the two are
// separate TestKinds and parsing is scoped per kind.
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

} // namespace

int main() {
  // ── mode ────────────────────────────────────────────────────────────────
  //
  // "soak" (the default, and everything below) swings the GEMM load on a
  // period of seconds and reports the post-ramp evidence. "pulse" steps every
  // device between idle and full load on a millisecond grid and fails the node
  // on the faults the steps provoke. An unknown mode is a configuration Error:
  // running the other mode would be a different test reported as this one.
  const char *mode = std::getenv("BURNIN_POWER_SWING_MODE");
  if (mode != nullptr && *mode != '\0' && std::strcmp(mode, "soak") != 0) {
    if (std::strcmp(mode, "pulse") == 0) {
      const int prc = pulse::run();
      // _Exit, not return: a device that hung mid-step leaves a kernel no
      // teardown can finish, and the verdict is already on stdout.
      std::fflush(stdout);
      std::fflush(stderr);
      std::_Exit(prc);
    }
    return soak::errored(kKeys, std::string("BURNIN_POWER_SWING_MODE=\"") + mode +
                                    "\" is neither \"soak\" nor \"pulse\"");
  }

  std::string cfgErr;

  // ── rack synchronisation (#686) ─────────────────────────────────────────
  //
  // Absent BURNIN_SYNC_START_UNIX_NS this is the legacy, per-node duty cycle,
  // byte-for-byte the behaviour below. Present, the on/off lengths come from
  // the shared schedule the operator stamped, and the per-node knobs must NOT
  // also be set: two sources of truth for one edge is a node out of phase.
  burnin::sync::Schedule sync;
  bool synced = false;
  if (!burnin::sync::parseEnv(&sync, &synced, &cfgErr)) return soak::errored(kKeys, cfgErr);
  if (synced && (std::getenv("BURNIN_POWER_SWING_ON_SECONDS") != nullptr ||
                 std::getenv("BURNIN_POWER_SWING_OFF_SECONDS") != nullptr)) {
    return soak::errored(kKeys, "BURNIN_POWER_SWING_ON_SECONDS/_OFF_SECONDS are set alongside a shared "
                                "BURNIN_SYNC_* schedule; the schedule decides the phases, so set one or the other");
  }

  // ── Group scope: the rack start barrier ─────────────────────────────────
  //
  // BURNIN_NRANKS set means every rank meets at the start barrier pulse mode
  // uses (rack_barrier.h), once its devices are set up and idle, and the
  // swing then runs on one grid from the instant the barrier agreed. The
  // operator's stamped schedule is the Node-scope answer to the same question;
  // both at once would be two anchors for one edge.
  rackbarrier::Config barrier;
  if (!rackbarrier::resolveConfig([](const char *k) { return std::getenv(k); }, &barrier, &cfgErr)) {
    return soak::errored(kKeys, "group start barrier: " + cfgErr);
  }
  if (barrier.enabled && synced) {
    return soak::errored(kKeys, "BURNIN_SYNC_START_UNIX_NS is set on a Group-scope rank; the group's start barrier "
                                "picks the start, and two anchors would put the ranks on different grids");
  }

  // ── duty-cycle configuration ────────────────────────────────────────────
  long onSeconds = 0, offSeconds = 0, rampWindowSeconds = 0;
  if (!soak::envLong("BURNIN_POWER_SWING_ON_SECONDS", 10, &onSeconds, &cfgErr) ||
      !soak::envLong("BURNIN_POWER_SWING_OFF_SECONDS", 10, &offSeconds, &cfgErr) ||
      !soak::envLong("BURNIN_POWER_SWING_RAMP_WINDOW_S", 3, &rampWindowSeconds, &cfgErr)) {
    return soak::errored(kKeys, cfgErr);
  }

  // Sane-bounds clamps, in the raise-and-warn style soak_core.cuh's own
  // BURNIN_SOAK_MATRIX_N clamp uses: a value outside these bounds is a
  // configuration mistake, not a reason to refuse a run outright.
  if (synced) {
    onSeconds = static_cast<long>(sync.onMs() / 1000);
    offSeconds = static_cast<long>(sync.offMs() / 1000);
  }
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

  // ── the duration-vs-cycle refusal ───────────────────────────────────────
  //
  // A run shorter than two full on+off cycles never completes even one clean
  // ramp-to-ramp comparison, so it cannot answer the question this kind
  // exists to ask. thermal-soak's own duration floor (soak::kMinDurationSeconds)
  // instead RAISES a too-short request and warns, because that floor is an
  // intrinsic property of the single duration value against itself — it
  // cannot be pushed far from what was asked.
  //
  // This is a different shape of problem and it gets a different answer:
  // REFUSE rather than raise. Two independently configured knobs are involved
  // here (BURNIN_DURATION_SECONDS and the on/off cycle length), and unlike
  // thermal-soak's small, bounded floor (15s), the gap between what was asked
  // and what the configured cycle needs can be large — a fleet's default
  // BURNIN_DURATION_SECONDS left unchanged against a deliberately long cycle
  // could need several times the requested duration. Silently running that
  // much longer than requested risks running past the pod deadline the
  // operator computed from the ORIGINAL, unraised duration — turning a
  // configuration mismatch into a pod eviction partway through, which reports
  // as an Error with a confusing kubelet-provided reason rather than as the
  // clear, immediate configuration refusal this is. Read BURNIN_DURATION_SECONDS
  // ourselves, before soak::run() gets to it, precisely so this refusal can
  // happen first.
  long durationSeconds = 0;
  std::string durErr;
  if (!soak::envLong("BURNIN_DURATION_SECONDS", soak::kDefaultDurationSeconds, &durationSeconds, &durErr)) {
    return soak::errored(kKeys, durErr);
  }
  const long cycleSeconds = synced ? static_cast<long>((sync.periodMs + 999) / 1000) : onSeconds + offSeconds;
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

  // Echoed before the soak so that even a run killed at its pod deadline
  // records what it was going to be judged against — the same reason
  // thermal_soak.cu echoes clock_floor_pct/temp_ceiling_c before its own run.
  std::printf("swing_on_seconds=%ld\n", onSeconds);
  std::printf("swing_off_seconds=%ld\n", offSeconds);
  std::printf("swing_ramp_window_s=%ld\n", rampWindowSeconds);

  soak::DutyCycle duty;
  duty.onSeconds = onSeconds;
  duty.offSeconds = offSeconds;
  duty.rampWindowSeconds = rampWindowSeconds;

  if (synced) {
    // THE PLANNED START MUST STILL BE AHEAD. A pod that came up after it — a
    // slow image pull, a late schedule — would join a rack already stepping,
    // out of phase with the cohort plan the facility ceiling was checked
    // against. That is a machinery problem, not a hardware verdict: Error, and
    // the operator's retry stamps the next start on the same grid.
    const long long now = wallNowNs();
    if (now >= sync.startUnixNs) {
      char reason[320];
      std::snprintf(reason, sizeof(reason),
                    "the planned synchronised start (BURNIN_SYNC_START_UNIX_NS=%lld) passed %.3f s before this "
                    "runner was ready; refusing to join a rack schedule already in progress",
                    sync.startUnixNs, static_cast<double>(now - sync.startUnixNs) / 1e9);
      return soak::errored(kKeys, reason);
    }

    // What the kernel says about the clock every edge is derived from. n/a is
    // declared only when the kernel positively reports the clock UNSYNCHRONISED
    // — then there is no error bound to report. A failed read is an omission.
    const burnin::sync::ClockState clk = burnin::sync::readClockState();
    if (clk.readable && clk.synchronised) {
      std::printf("sync_clock_est_error_ms=%.3f\n", clk.estErrorMs);
      std::printf("sync_clock_max_error_ms=%.3f\n", clk.maxErrorMs);
    } else if (clk.readable) {
      soak::warn("the kernel reports this node's clock UNSYNCHRONISED; its steps are aligned to the rack only "
                 "as well as its free-running clock happens to be");
      std::printf("sync_clock_est_error_ms=n/a\n");
      std::printf("sync_clock_max_error_ms=n/a\n");
    }
    std::printf("sync_period_ms=%lld\n", sync.periodMs);
    std::printf("sync_on_ms=%lld\n", sync.onMs());
    std::printf("sync_phase_offset_ms=%lld\n", sync.offsetMs);
    std::printf("sync_wait_s=%.3f\n", static_cast<double>(sync.startUnixNs - now) / 1e9);
    std::fflush(stdout);

    // Wait, with the devices untouched, until shortly before the start.
    const long long wakeAt = sync.startUnixNs - kSyncWakeHeadroomNs;
    for (long long t = wallNowNs(); t < wakeAt; t = wallNowNs()) {
      const long long ms = (wakeAt - t) / 1000000LL;
      soak::sleepMillis(ms > 1000 ? 1000 : (ms < 1 ? 1 : ms));
    }

    // Map the wall-clock schedule onto the engine's CLOCK_MONOTONIC timebase
    // once, as late as possible. Both clocks are slewed alike by the time
    // daemon; only a STEP of the wall clock after this point would move the
    // edges, and stepping a clock mid-run is what the daemon's own
    // configuration exists to prevent.
    const double monoAtMap = soak::nowSeconds();
    const long long wallAtMap = wallNowNs();
    auto toMono = [monoAtMap, wallAtMap](long long wallNs) {
      return monoAtMap + static_cast<double>(wallNs - wallAtMap) / 1e9;
    };
    auto toWall = [monoAtMap, wallAtMap](double mono) {
      return wallAtMap + static_cast<long long>((mono - monoAtMap) * 1e9);
    };
    duty.onSeconds = static_cast<double>(sync.onMs()) / 1000.0;
    duty.offSeconds = static_cast<double>(sync.offMs()) / 1000.0;
    if (duty.rampWindowSeconds > duty.onSeconds) duty.rampWindowSeconds = duty.onSeconds;
    duty.windowStart = toMono(sync.startUnixNs);
    duty.schedule = [sync, toMono, toWall](double mono) {
      const burnin::sync::Phase p = burnin::sync::phaseAt(sync, toWall(mono));
      soak::DutyPhase out;
      out.on = p.on;
      out.until = toMono(p.untilNs);
      out.edge = toMono(p.edgeNs);
      return out;
    };
  }

  if (barrier.enabled) {
    // The root's listener opens before device setup, so a worker that is set
    // up first finds a backlog to wait in rather than a refused connection.
    int barrierFd = -1;
    if (barrier.rank == 0) {
      barrierFd = rackbarrier::listenOn(barrier.port, &cfgErr);
      if (barrierFd < 0) return soak::errored(kKeys, "group start barrier: " + cfgErr);
    }
    // The gate runs inside soak::run(), after setup. It sets the grid: OFF
    // until the agreed start, then on/off from it, on CLOCK_MONOTONIC. The
    // window is counted from the start so the wait does not eat the duration.
    duty.startGate = [&barrier, barrierFd, &duty]() -> std::string {
      rackbarrier::Outcome bo;
      std::string err;
      const bool ok = barrier.rank == 0
                          ? rackbarrier::runRoot(barrierFd, barrier, rackbarrier::realtimeNs, &bo, &err)
                          : rackbarrier::runWorker(barrier, rackbarrier::realtimeNs, &bo, &err);
      if (!ok) return "group start barrier: " + err;
      std::printf("sync_barrier_wait_ms=%.3f\n", bo.waitNs / 1e6);
      if (barrier.rank == 0) {
        std::printf("sync_barrier_ranks=%d\n", bo.ranks);
        std::printf("sync_barrier_skew_bound_ms=%.3f\n", bo.skewBoundNs / 1e6);
        std::printf("sync_barrier_clock_offset_max_ms=%.3f\n", bo.offsetMaxNs / 1e6);
      }
      std::fflush(stdout);
      const double anchor = soak::nowSeconds() + static_cast<double>(bo.startNs - wallNowNs()) / 1e9;
      const double on = duty.onSeconds, off = duty.offSeconds;
      duty.windowStart = anchor;
      duty.schedule = [anchor, on, off](double mono) {
        const burnin::sync::GridPhase g = burnin::sync::gridPhaseAt(anchor, on, off, mono);
        soak::DutyPhase p;
        p.on = g.on;
        p.until = g.until;
        p.edge = g.edge;
        return p;
      };
      return "";
    };
  }

  soak::Measurement m;
  const int rc = soak::run(kKeys, kDeviceFold, &m, &duty);
  if (rc != 0) return rc; // Skip, Error, or a fault latched mid-soak; the marker is already printed.

  // Correctness only — see the header comment above. No throttleEvents check,
  // no swing_* gate: those are evidence, reported unconditionally by the
  // engine above, and this kind is explicitly thresholdless on them until a
  // real transient has been observed on this project's own fleet.
  char reason[512];
  if (m.miscompares > 0) {
    std::snprintf(reason, sizeof(reason),
                  "%llu element(s) of the result changed under load across %ld duty-cycle "
                  "transition(s) — silent data corruption, not a power-delivery finding",
                  m.miscompares, m.swingTransitions);
    return soak::fail(kKeys, reason);
  }
  if (m.nonfinite > 0) {
    std::snprintf(reason, sizeof(reason), "%llu non-finite value(s) in the result under load",
                  m.nonfinite);
    return soak::fail(kKeys, reason);
  }
  // Data the part could not protect, gpu-burn's rule (ecc_gate.h, #950). Not a
  // swing threshold: an uncorrected error is a fault at any load.
  if (std::string why; eccgate::judge(m.eccKnown, m.eccUncorrected, eccgate::kNvidiaUncorrected, &why)) {
    return soak::fail(kKeys, why);
  }

  return soak::pass(kKeys);
}
