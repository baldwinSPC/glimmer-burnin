// thermal_soak_rocm.cc — the AMD runner image for the "thermal-soak" TestKind,
// selected per node via spec.runner.imagesByVendor ({vendor: amd}).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// The engine is soak_core_rocm.h, shared byte-identically with gpu-burn-rocm.
// This file is one half of "two kinds, two assertion sets, one implementation":
// it supplies this kind's stdout vocabulary and its assertions, and nothing
// else. The question it asks is
//
//     did the part stay at clock, and cool enough not to trip a protective
//     throttle, for the whole window?
//
// gpu-burn-rocm asks whether the answers stayed RIGHT while it was that hot.

#include <cstdlib>
#include <cstdio>
#include <string>

#include "soak_core_rocm.h"

namespace {

// Device-fold direction, docs/dev/multi-device.md. The GATED metric
// (sustained_clock_pct — see main()'s clock-floor check below) is listed
// FIRST: soak::run() names the primaryKey passed to devices::fold() from this
// table's first entry.
namespace devices = burnin::devices;
const std::vector<devices::FoldRule> kDeviceFold = {
    {"sustained_clock_pct", devices::Fold::Min},
    {"sustained_throughput_tflops", devices::Fold::Min},
    {"peak_temp_c", devices::Fold::Max},
    {"peak_power_w", devices::Fold::Max},
    {"miscompares", devices::Fold::Sum},
    {"nonfinite_count", devices::Fold::Sum},
};

// The stdout vocabulary for this kind. These spellings are not free: the
// operator's alias table (pkg/runner/parse.go, "thermal-soak") already maps
// them, so the AMD image and the NVIDIA image land on the same canonical
// metric names and a fleet charts both as one series.
const soak::Keys kKeys = {
    /*markerPrefix=*/"THERMAL_SOAK",
    /*elapsed=*/"soak_seconds=",
    /*temp=*/"peak_temp_c=",
    /*power=*/"peak_power_w=",
    /*throttle=*/"throttle_count=",
    /*iterations=*/"iterations_completed=",
    /*miscompares=*/"miscompares=",
    /*tflops=*/"sustained_throughput_tflops=",
};

// THE TEMPERATURE CEILING IS APU-CALIBRATED AND IT IS NOT THE NVIDIA NUMBER.
//
// Strix Halo runs hot BY DESIGN. Community measurement puts ordinary sustained
// inference at 87-91 C edge, and a Framework board has been observed holding
// 98.8 C for hours without throttling. The NVIDIA runner's ceiling would
// therefore fail every healthy Halo in a fleet, continuously, and every failure
// would arrive in the shape of a hardware verdict.
//
// 100 C is chosen as a ceiling the part is not expected to reach in normal
// operation while still being under the junction limit where the driver itself
// intervenes. It is a STARTING POINT from published behaviour, not a measured
// threshold, and the hardware pass (issue #320) is where it gets replaced by a
// number this fleet actually observed. Do not tighten it on intuition: the
// intuitive value is the discrete-GPU one, and it is wrong here.
constexpr double kDefaultMaxTempC = 100.0;

// The sustained-clock floor, as a percentage of the ladder's top level.
//
// Deliberately looser than clockprobe-rocm's 60. A soak is long enough that
// ordinary thermal management legitimately pulls clocks down — that is the
// part working, not failing — and this floor exists only to catch a collapse.
// clockprobe is the test that judges sustained clock precisely, on a short
// window, before heat is a factor.
constexpr double kDefaultMinClockPct = 40.0;

}  // namespace

static int runMain() {
	std::string cfgErr;
	long durationSeconds = 0, matrixN = 0;
	double minClockPct = 0, maxTempC = 0;
	if (!soak::envLong("BURNIN_DURATION_SECONDS", soak::kDefaultDurationSeconds, &durationSeconds,
	                   &cfgErr) ||
	    !soak::envLong("SOAK_MATRIX_N", soak::kDefaultMatrixN, &matrixN, &cfgErr) ||
	    !soak::envDouble("THERMAL_SOAK_MIN_CLOCK_PCT", kDefaultMinClockPct, &minClockPct,
	                     &cfgErr) ||
	    !soak::envDouble("THERMAL_SOAK_MAX_TEMP_C", kDefaultMaxTempC, &maxTempC, &cfgErr)) {
		return soak::errored(kKeys, cfgErr);
	}
	if (durationSeconds < soak::kMinDurationSeconds) {
		soak::warn("BURNIN_DURATION_SECONDS raised to the " +
		           std::to_string(soak::kMinDurationSeconds) + "s floor");
		durationSeconds = soak::kMinDurationSeconds;
	}
	if (matrixN < soak::kMinMatrixN || matrixN > soak::kMaxMatrixN) {
		soak::warn("SOAK_MATRIX_N clamped into range");
		matrixN = std::min<long>(std::max<long>(matrixN, soak::kMinMatrixN), soak::kMaxMatrixN);
	}

	// Device enumeration, per-device identity and matrix_n now live in
	// soak::run() / setupDevice() — see docs/dev/multi-device.md. matrix_n is
	// still printed there (device 0 only); duration_requested_s is this
	// process's config, printed here.
	std::printf("duration_requested_s=%ld\n", durationSeconds);
	std::printf("clock_floor_pct=%.2f\ntemp_ceiling_c=%.2f\n", minClockPct, maxTempC);

	const soak::Measurement m = soak::run(kKeys, kDeviceFold, durationSeconds, static_cast<int>(matrixN));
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

	// ── this kind's assertions ───────────────────────────────────────────────
	// Correctness failures are reported here too, even though gpu-burn is the
	// kind that exists for them: a part that changed its answer during a
	// thermal soak has failed the soak, and staying silent about it because
	// another kind owns the question would let a run pass on evidence of
	// corruption it had in hand.
	if (m.miscompares > 0) {
		return soak::fail(kKeys, std::to_string(m.miscompares) +
		                             " bitwise miscompare(s) against the reference under load");
	}
	if (m.nonfinite > 0) {
		return soak::fail(kKeys,
		                  std::to_string(m.nonfinite) + " non-finite value(s) in the result under load");
	}
	// No "iterations == 0" check here: m.iterations is device 0's count
	// specifically (evidence, not folded), and device 0 alone reading zero
	// while other devices measured fine must not discard their result.
	// soak::run() already refuses to return m.ok when NO device produced any
	// iteration at all.

	// An unread sensor is an unjudged part, not a cool one. The ceiling and the
	// floor below used to apply only when a value existed, so a missing or
	// renamed hwmon node removed the gate instead of failing it. m.tempUnread /
	// m.clockUnread name every device that ran but delivered no sample, so one
	// device reading fine cannot vouch for another that did not.
	if (!m.tempKnown || !m.tempUnread.empty()) {
		return soak::errored(
		    kKeys, "no temperature could be read (hwmon junction/edge/mem label or temp1_input) for device " +
		               (m.tempUnread.empty() ? std::string("0") : m.tempUnread) +
		               "; the " + std::to_string(static_cast<int>(maxTempC)) +
		               "C ceiling was not judged; hardware unjudged");
	}
	if (!m.clockKnown || !m.clockUnread.empty()) {
		return soak::errored(
		    kKeys, "no clock could be read from pp_dpm_sclk for device " +
		               (m.clockUnread.empty() ? std::string("0") : m.clockUnread) + "; the " +
		               std::to_string(static_cast<int>(minClockPct)) +
		               "% clock floor was not judged; hardware unjudged");
	}
	if (m.peakTempC > maxTempC) {
		char reason[192];
		std::snprintf(reason, sizeof(reason), "peak temperature %.0fC exceeded the %.0fC ceiling",
		              m.peakTempC, maxTempC);
		return soak::fail(kKeys, reason);
	}
	if (m.sustainedClockPct < minClockPct) {
		char reason[192];
		std::snprintf(reason, sizeof(reason),
		              "sustained clock %.1f%% of the ladder top fell below the %.1f%% floor",
		              m.sustainedClockPct, minClockPct);
		return soak::fail(kKeys, reason);
	}
	return soak::pass(kKeys);
}

// #564: line-buffer stdout so every line already printed survives a crash —
// a container log is a pipe, fully buffered by default, and a SIGSEGV used to
// take the runner's own diagnosis with it — and leave through std::_Exit, so
// the HIP runtime's teardown cannot replace the exit code this runner decided
// with a SIGSEGV of its own. Measured on gfx1151: after a failed code-object
// load every -rocm runner exited 139 with empty stdout.
int main() {
	std::setvbuf(stdout, nullptr, _IOLBF, 0);
	const int rc = runMain();
	std::fflush(stdout);
	std::fflush(stderr);
	std::_Exit(rc);
}
