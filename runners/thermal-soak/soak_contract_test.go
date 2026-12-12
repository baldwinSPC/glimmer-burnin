// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Package thermalsoak holds no Go code. It exists so that the seam between the
// two CUDA soak runners and the operator has a test that CI runs.
//
// Both runners are C++; their sources cannot import pkg/runner and so cannot
// check themselves the way runners/host-health and runners/memory-stress do.
// What is checkable without a GPU is the part that actually breaks silently:
// the KEY VOCABULARY. A runner prints its own key names, pkg/runner maps them
// to the canonical names a threshold is written against, and nothing at runtime
// reconciles a disagreement. Two keys that normalise onto one canonical name
// silently discard a measurement — parsing is last-occurrence-wins — and the
// symptom is a node nobody can accept for reasons nobody can see, discovered
// after the hardware is no longer under test.
//
// So these tests read the runners' own sources, extract every `key=` literal
// they can emit, and run the lot through the real parser. That is why every
// metric key in soak_core.cuh and in the two mains is written as a string
// literal ending in '=' and printed with "%s": it makes the emitted vocabulary
// mechanically extractable rather than a thing a reviewer has to keep in their
// head.
package thermalsoak

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

const (
	thermalSoakDir     = "."
	gpuBurnDir         = "../gpu-burn"
	powerSwingDir      = "../power-swing"
	clockprobeDir      = "../clockprobe"
	thermalSoakRocmDir = "../thermal-soak-rocm"
	gpuBurnRocmDir     = "../gpu-burn-rocm"
	powerSwingRocmDir  = "../power-swing-rocm"
	pcieLinkDir        = "../pcie-link-soak"
	pcieLinkRocmDir    = "../pcie-link-soak-rocm"
	p2pLinkSoakDir     = "../p2p-link-soak"
	p2pLinkSoakRocmDir = "../p2p-link-soak-rocm"
	cpuBenchDir        = "../cpu-bench"
)

// sharedSources are byte-identical in both runner directories. They are copies
// rather than a shared path because the publish-runner workflow builds each
// runner with its OWN directory as the Docker build context, and COPY cannot
// reach outside a build context.
var sharedSources = []string{"soak_core.cuh", "nvml_dynamic.h", "kmsg/kmsg_watch.h", "soak_series.h"}

// otherSoakDirs are every OTHER directory that carries a byte-identical copy
// of sharedSources, checked against thermal-soak as the canonical copy.
// power-swing joined gpu-burn here for the same reason gpu-burn was here
// first: it shares thermal-soak's engine byte-for-byte (soak_core.cuh,
// nvml_dynamic.h, kmsg/kmsg_watch.h) and differs only in its own main().
var otherSoakDirs = map[string]string{
	"gpu-burn":    gpuBurnDir,
	"power-swing": powerSwingDir,
}

// TestSharedSoakSourcesAreIdentical is what makes "two kinds, one
// implementation" a fact rather than an intention — now three kinds sharing
// it.
//
// The runners are only comparable — same load, same sampler, so
// sustainedThroughputTflops means the same thing across all of them — for as
// long as the copies agree. A fix applied to one copy and not the others would
// leave two tests silently measuring different things under one set of metric
// names, which is precisely the failure pkg/contract's naming rules exist to
// prevent.
func TestSharedSoakSourcesAreIdentical(t *testing.T) {
	for _, name := range sharedSources {
		a, err := os.ReadFile(filepath.Join(thermalSoakDir, name))
		if err != nil {
			t.Fatalf("reading thermal-soak/%s: %v", name, err)
		}
		for _, other := range sortedDirNames(otherSoakDirs) {
			dir := otherSoakDirs[other]
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("reading %s/%s: %v", other, name, err)
			}
			if string(a) != string(b) {
				t.Errorf("%s has drifted between runners/thermal-soak and runners/%s (%d vs %d bytes); "+
					"copy one over the other", name, other, len(a), len(b))
			}
		}
	}
}

// TestKmsgWatchIsIdenticalAcrossEverySoakRunner is the N-WAY version of the
// check above, for the one file kmsg/kmsg_watch.h's own header comment
// promises is identical everywhere: thermal-soak, gpu-burn, power-swing, all
// three -rocm counterparts, and cpu-bench, which reads host machine checks
// through the same Watch. Seven today; the count is not the point, agreement
// is.
//
// It lives here rather than in runners/sharedsource_test.go because that
// guard's scan is deliberately top-level-only (os.ReadDir, no recursion), so a
// file inside a kmsg/ subdirectory — needed because runners/thermal-soak/
// already holds this Go package and cannot also hold a .cc file — is invisible
// to it. Nothing else checks the ROCm pair's copies, or checks any copy against
// the NVIDIA ones, without this.
//
// The highest-risk code in kmsg/kmsg_watch.h is the OS-facing fd/lseek/EPIPE
// mechanics, reused byte-for-byte by every one of them rather than hand-folded
// separately into each engine — see that file's own header comment for why a
// second, independently-maintained copy of exactly that logic is the drift this
// project's "duplication that has to be checked" rule exists to catch.
func TestKmsgWatchIsIdenticalAcrossEverySoakRunner(t *testing.T) {
	const rel = "kmsg/kmsg_watch.h"
	dirs := map[string]string{
		"thermal-soak":      thermalSoakDir,
		"gpu-burn":          gpuBurnDir,
		"power-swing":       powerSwingDir,
		"thermal-soak-rocm": thermalSoakRocmDir,
		"gpu-burn-rocm":     gpuBurnRocmDir,
		"power-swing-rocm":  powerSwingRocmDir,
		// Not soak engines, but the same window-scoped kernel-log watch (#942).
		"pcie-link-soak":      pcieLinkDir,
		"pcie-link-soak-rocm": pcieLinkRocmDir,
		// Not soak_core engines, but the same kernel-log watch over their own
		// peer-link soak window (#941).
		"p2p-link-soak":      p2pLinkSoakDir,
		"p2p-link-soak-rocm": p2pLinkSoakRocmDir,
		"cpu-bench":          cpuBenchDir,
	}
	const canonical = "thermal-soak"
	want, err := os.ReadFile(filepath.Join(dirs[canonical], rel))
	if err != nil {
		t.Fatalf("reading %s/%s: %v", canonical, rel, err)
	}
	for _, name := range sortedDirNames(dirs) {
		if name == canonical {
			continue
		}
		got, err := os.ReadFile(filepath.Join(dirs[name], rel))
		if err != nil {
			t.Fatalf("reading %s/%s: %v", name, rel, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s/%s has drifted from %s/%s (%d vs %d bytes); copy one over the other — "+
				"the fd/lseek/EPIPE mechanics in this file are meant to be ONE implementation, "+
				"not several independently-maintained copies of similar logic",
				name, rel, canonical, rel, len(got), len(want))
		}
	}
}

func sortedDirNames(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestEveryCudaRunnerCarriesTheOneNvmlHeader names the runners that resolve
// NVML through nvml_dynamic.h and holds each copy byte-identical to this
// runner's.
//
// clockprobe and gemm-sweep used to carry a SUBSET without the ECC entry
// points, checked here constant by constant. #952 gave them, vram-pattern and
// memory-bw the memory-health reads (mem_health.h), so there is now one
// header. runners/sharedsource_test.go already refuses two copies that differ,
// but it is derived from filenames: a deleted or renamed copy would simply stop
// being shared and that sweep would pass. These are ABI constants — a shifted
// throttle bit or memory-location value makes a runner mis-read the driver and
// nothing at runtime would notice — so the list is named.
func TestEveryCudaRunnerCarriesTheOneNvmlHeader(t *testing.T) {
	want, err := os.ReadFile(filepath.Join(thermalSoakDir, "nvml_dynamic.h"))
	if err != nil {
		t.Fatalf("reading the soak header: %v", err)
	}
	for _, dir := range []string{gpuBurnDir, powerSwingDir, clockprobeDir, "../gemm-sweep", "../vram-pattern", "../memory-bw",
		"../compute-smoke", "../compute-smoke-sm10x"} {
		got, err := os.ReadFile(filepath.Join(dir, "nvml_dynamic.h"))
		if err != nil {
			t.Errorf("%s must carry nvml_dynamic.h: %v", dir, err)
			continue
		}
		if string(got) != string(want) {
			t.Errorf("%s/nvml_dynamic.h differs from thermal-soak's; it is one NVML ABI and must stay "+
				"byte-identical (copy it, do not edit one side)", dir)
		}
	}
}

// emittedKeyPattern finds every metric key a runner can print. The '=' is part
// of the literal by construction (see the package comment), so this finds the
// keys from the shared engine, the per-kind Keys tables and the one-off printfs
// alike.
var emittedKeyPattern = regexp.MustCompile(`"([a-z][a-zA-Z0-9_]*)=`)

func emittedKeys(t *testing.T, dir string, files ...string) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, f := range files {
		src, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatalf("reading %s/%s: %v", dir, f, err)
		}
		for _, m := range emittedKeyPattern.FindAllStringSubmatch(string(src), -1) {
			seen[m[1]] = true
		}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		t.Fatalf("no metric keys found in %s; the extraction pattern no longer matches the source", dir)
	}
	return keys
}

// canonicalise maps each raw key to the canonical name the operator will store
// it under, one key at a time so that a collision is visible instead of being
// silently resolved by last-occurrence-wins.
func canonicalise(t *testing.T, kind string, keys []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, raw := range keys {
		res := runner.Parse(kind, raw+"=1", 0)
		if len(res.InvalidNames) != 0 {
			t.Errorf("%s: key %q normalises to a name the contract rejects: %v", kind, raw, res.InvalidNames)
			continue
		}
		if len(res.Metrics) != 1 {
			t.Errorf("%s: key %q parsed to %d metrics, want exactly 1: %v", kind, raw, len(res.Metrics), res.Metrics)
			continue
		}
		for name := range res.Metrics {
			out[raw] = name
		}
	}
	return out
}

func TestEmittedKeysObeyTheContract(t *testing.T) {
	cases := []struct {
		kind  string
		dir   string
		files []string
	}{
		{"thermal-soak", thermalSoakDir, []string{"thermal_soak.cu", "soak_core.cuh", "nvml_dynamic.h"}},
		{"gpu-burn", gpuBurnDir, []string{"gpu_burn.cu", "soak_core.cuh", "nvml_dynamic.h"}},
		{"power-swing", powerSwingDir, []string{"power_swing.cu", "soak_core.cuh", "nvml_dynamic.h", "pulse_train.cuh"}},
	}

	for _, c := range cases {
		byRaw := canonicalise(t, c.kind, emittedKeys(t, c.dir, c.files...))

		// Every canonical name must survive the grammar. A name rejected at
		// delivery time fails after the run has finished and the hardware is no
		// longer under test.
		for raw, name := range byRaw {
			if err := contract.ValidateMetricName(name); err != nil {
				t.Errorf("%s: %q -> %q: %v", c.kind, raw, name, err)
			}
		}

		// The collision check, and the reason this test exists. Two of this
		// runner's keys landing on one canonical name would throw one of two
		// real measurements away, quietly.
		owner := map[string]string{}
		for _, raw := range sortedKeys(byRaw) {
			name := byRaw[raw]
			if first, clash := owner[name]; clash {
				t.Errorf("%s: keys %q and %q both normalise to %q; parsing is last-occurrence-wins, "+
					"so one of the two measurements would be silently discarded", c.kind, first, raw, name)
				continue
			}
			owner[name] = raw
		}

		// A dimensional quantity that loses its unit suffix is stored as a bare
		// number: it charts happily and compares against nothing. This is the
		// trap that makes "..._mhz" unusable without an alias, and it is why the
		// clock keys are emitted in lowerCamelCase instead.
		for _, name := range []string{"smClockMHz", "memClockMHz", "ratedBoostClockMHz"} {
			if contract.UnitOf(name) != contract.UnitMegahertz {
				t.Errorf("%s: %q no longer declares MHz", c.kind, name)
			}
			if !containsValue(byRaw, name) {
				t.Errorf("%s: clock metric %q is not emitted; a soak that reports no clock cannot "+
					"support a sustained-clock gate", c.kind, name)
			}
		}
	}
}

// TestPulseModeVocabularyIsRegistered pins power-swing's pulse mode
// (runners/power-swing/pulse_train.cuh) to pkg/contract. Every key it emits
// must land on a REGISTERED name — a built-in kind's unregistered gate is
// reported Unsound, and the fault counters the runner fails on are the ones a
// profile is invited to gate — and the counters it may declare unmeasurable
// must arrive as n/a, never as a number.
func TestPulseModeVocabularyIsRegistered(t *testing.T) {
	byRaw := canonicalise(t, "power-swing", emittedKeys(t, powerSwingDir, "pulse_train.cuh"))
	pulseKeys := 0
	for raw, name := range byRaw {
		if _, ok := contract.Lookup(name); !ok {
			t.Errorf("pulse mode emits %q -> %q, which pkg/contract does not register", raw, name)
		}
		if len(raw) > 6 && raw[:6] == "pulse_" {
			pulseKeys++
		}
	}
	if pulseKeys < 15 {
		t.Fatalf("found only %d pulse_ keys in pulse_train.cuh; the extraction no longer matches the source", pulseKeys)
	}

	for _, name := range []string{
		"pulseLostDevices", "pulseXidEvents", "pulseEccUncorrected", "pulsePowerCapDrops",
		"pulseHwSlowdownEvents", "miscompares", "nonfiniteCount",
	} {
		if !containsValue(byRaw, name) {
			t.Errorf("pulse mode does not emit %q, a fault it fails the node on", name)
		}
		if !contract.SafeToThresholdOn(name) {
			t.Errorf("%q is a fault counter pulse mode fails on, but pkg/contract marks it unsafe to gate", name)
		}
	}
	// The Group start barrier's figures (rack_barrier.h, printed by
	// pulse_train.cuh) are registered with a Combination, so a Group fold keeps
	// them instead of dropping a key the ranks disagree on.
	for _, name := range []string{"syncBarrierRanks", "syncBarrierSkewBoundMs", "syncBarrierClockOffsetMaxMs", "syncBarrierWaitMs"} {
		if !containsValue(byRaw, name) {
			t.Errorf("pulse mode does not emit %q", name)
		}
		if contract.CombinationFor(name) == contract.CombineUnclassified {
			t.Errorf("%q has no Combination; a Group fold would drop it", name)
		}
	}
	// The power figures are NVML-averaged and cannot resolve a millisecond
	// edge; none may be offered as a gate.
	for _, name := range []string{"pulsePowerDeltaW", "pulsePowerOnW", "pulseMinClockPct", "pulseStepLagMaxMs"} {
		if contract.SafeToThresholdOn(name) {
			t.Errorf("%q is evidence only; pkg/contract must not mark it safe to gate", name)
		}
	}

	out := "pulse_power_cap_drops=n/a\npulse_ecc_uncorrected=n/a\npulse_hw_slowdown_events=n/a\n" +
		"pulse_power_delta_w=n/a\npulse_lost_devices=0\nPOWER_SWING_PASS\n"
	res := runner.Parse("power-swing", out, 0)
	for _, name := range []string{"pulsePowerCapDrops", "pulseEccUncorrected", "pulseHwSlowdownEvents", "pulsePowerDeltaW"} {
		if !res.IsUnmeasurable(name) {
			t.Errorf("%s=n/a was not recorded as unmeasurable: %v", name, res.Unmeasurable)
		}
		if v, stored := res.Metrics[name]; stored {
			t.Errorf("%s=%q leaked into Metrics; the sentinel denies a measurement", name, v)
		}
	}
	if res.Metrics["pulseLostDevices"] != "0" {
		t.Errorf("pulseLostDevices = %v, want a stored 0", res.Metrics)
	}
}

// TestBothKindsReportTheSameMeasurands is the "two kinds, two assertion sets,
// one implementation" invariant, stated where it can fail loudly.
//
// The two runners share their entire engine, so every measurand one produces
// the other must produce too — under a DIFFERENT raw key, because the operator's
// alias tables already pin different spellings, but onto the SAME canonical
// name. If that ever stops being true, a fleet charting one metric across both
// kinds is charting two different quantities.
func TestBothKindsReportTheSameMeasurands(t *testing.T) {
	thermal := canonicalise(t, "thermal-soak",
		emittedKeys(t, thermalSoakDir, "thermal_soak.cu", "soak_core.cuh"))
	burn := canonicalise(t, "gpu-burn",
		emittedKeys(t, gpuBurnDir, "gpu_burn.cu", "soak_core.cuh"))

	// The measurands the engine produces for both kinds. Anything specific to
	// one kind's own assertions (thermal-soak's clock floor and temperature
	// ceiling) is deliberately not here.
	shared := []string{
		"elapsedS", "iterationsCompleted", "miscompares", "sdcDetections",
		"nonfiniteCount", "sustainedThroughputTflops", "sustainedClockPct",
		"gpuTempC", "powerDrawW", "throttleEvents", "xidEvents", "deviceLost",
	}
	for _, name := range shared {
		if !containsValue(thermal, name) {
			t.Errorf("thermal-soak does not produce %q", name)
		}
		if !containsValue(burn, name) {
			t.Errorf("gpu-burn does not produce %q", name)
		}
	}

	// And the spellings really are different, so this is not a vacuous claim:
	// the same measurand arrives under gpu_burn's own vocabulary on one side and
	// the soak vocabulary on the other.
	for _, name := range []string{"miscompares", "iterationsCompleted", "elapsedS", "gpuTempC"} {
		if rawFor(thermal, name) == rawFor(burn, name) {
			t.Errorf("%q is emitted under the same raw key by both kinds (%q); the alias tables in "+
				"pkg/runner exist because the two kinds' vocabularies differ", name, rawFor(thermal, name))
		}
	}
}

// TestEccIsDeclaredUnmeasurableNotZeroed pins the GB10 path.
//
// GB10's unified LPDDR5X has on-die ECC that NVML cannot see, so
// nvmlDeviceGetEccMode answers NOT_SUPPORTED and there is no counter to read.
// The runner emits the reserved "n/a" value to DECLARE that, which lands in
// Result.Unmeasurable and never in Result.Metrics. Emitting 0 instead would be
// a lie about a quantity nobody measured, and omitting the key would fail every
// healthy Spark in the fleet against an `eccErrors Equal 0` threshold.
func TestEccIsDeclaredUnmeasurableNotZeroed(t *testing.T) {
	for _, kind := range []string{"thermal-soak", "gpu-burn"} {
		res := runner.Parse(kind, "ecc_errors=n/a\nGPU_OK\n", 0)
		if !res.IsUnmeasurable("eccErrors") {
			t.Errorf("%s: ecc_errors=n/a was not recorded as unmeasurable: %v", kind, res.Unmeasurable)
		}
		if v, stored := res.Metrics["eccErrors"]; stored {
			t.Errorf("%s: eccErrors=%q leaked into Metrics; the sentinel denies a measurement", kind, v)
		}

		// The other half of the rule: a part that HAS ECC reports a number, and
		// that number must land as an ordinary metric.
		measured := runner.Parse(kind, "ecc_errors=0\n", 0)
		if measured.IsUnmeasurable("eccErrors") {
			t.Errorf("%s: a measured zero was treated as a declaration of unmeasurability", kind)
		}
		if measured.Metrics["eccErrors"] != "0" {
			t.Errorf("%s: eccErrors = %v, want a stored 0", kind, measured.Metrics)
		}
	}
}

// TestAcceptanceMetricsAreSafeToThresholdOn guards the profiles the READMEs
// recommend. A threshold on a metric pkg/contract marks as evidence-only is one
// that passes or fails on noise while looking exactly like a hardware
// judgement.
func TestAcceptanceMetricsAreSafeToThresholdOn(t *testing.T) {
	for _, name := range []string{
		"miscompares", "sdcDetections", "nonfiniteCount", "throttleEvents",
		"sustainedClockPct", "eccErrors", "gpuTempC", "elapsedS",
		"iterationsCompleted", "sustainedThroughputTflops",
	} {
		if !contract.SafeToThresholdOn(name) {
			t.Errorf("%q is recommended as an acceptance threshold but pkg/contract marks it "+
				"unsafe to threshold on", name)
		}
	}
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func containsValue(m map[string]string, want string) bool {
	for _, v := range m {
		if v == want {
			return true
		}
	}
	return false
}

func rawFor(m map[string]string, want string) string {
	for k, v := range m {
		if v == want {
			return k
		}
	}
	return ""
}

// TestExtendedTelemetryKeysLandOnRegisteredNames pins the NVML telemetry the
// soak engine reads beyond its sampled fields (#652): each raw key it can print
// must canonicalise, in every soak kind, to the registry name below, and the
// printed-key table must list exactly the keys the fold table folds, or a
// metric would be folded and never printed (or the reverse).
func TestExtendedTelemetryKeysLandOnRegisteredNames(t *testing.T) {
	want := map[string]string{
		"peak_mem_temp_c":         "peakMemTempC",
		"min_thermal_margin_c":    "minThermalMarginC",
		"peak_fan_speed_pct":      "peakFanSpeedPct",
		"power_violation_s":       "powerViolationS",
		"thermal_violation_s":     "thermalViolationS",
		"board_limit_violation_s": "boardLimitViolationS",
		"reliability_violation_s": "reliabilityViolationS",
		"min_pcie_link_gen":       "minPcieLinkGen",
		"min_pcie_link_width":     "minPcieLinkWidth",
		"max_pcie_link_gen":       "maxPcieLinkGen",
		"max_pcie_link_width":     "maxPcieLinkWidth",
		"pcie_replay_count":       "pcieReplayErrors",
		"enforced_power_limit_w":  "enforcedPowerLimitW",
		"default_power_limit_w":   "defaultPowerLimitW",
		"power_limit_ratio_pct":   "powerLimitRatioPct",
	}
	for _, kind := range []string{"thermal-soak", "gpu-burn", "power-swing"} {
		for raw, canon := range want {
			res := runner.Parse(kind, raw+"=1\n", 0)
			if _, ok := res.Metrics[canon]; !ok || len(res.Metrics) != 1 {
				t.Errorf("%s: %q parsed to %v, want exactly %q", kind, raw, res.Metrics, canon)
			}
			na := runner.Parse(kind, raw+"=n/a\n", 0)
			if !na.IsUnmeasurable(canon) {
				t.Errorf("%s: %q=n/a was not recorded as unmeasurable", kind, raw)
			}
			if _, ok := contract.Lookup(canon); !ok {
				t.Errorf("%q is not registered", canon)
			}
		}
	}

	src, err := os.ReadFile(filepath.Join(thermalSoakDir, "soak_core.cuh"))
	if err != nil {
		t.Fatal(err)
	}
	fold := map[string]bool{}
	for _, m := range regexp.MustCompile(`\{"([a-z0-9_]+)", devices::Fold::(?:Min|Max|Sum)\}`).FindAllStringSubmatch(string(src), -1) {
		if _, ok := want[m[1]]; ok {
			fold[m[1]] = true
		}
	}
	printed := map[string]bool{}
	for _, m := range regexp.MustCompile(`\{"([a-z0-9_]+)=", "([a-z0-9_]+)=", \d, kSrc\w+, (?:true|false)\}`).FindAllStringSubmatch(string(src), -1) {
		printed[m[1]] = true
		if m[2] != m[1]+"_worst_device_index" {
			t.Errorf("%s: worst-device key is %q, want %s_worst_device_index", m[1], m[2], m[1])
		}
	}
	for raw := range want {
		if !fold[raw] {
			t.Errorf("%s is not in kTelemetryFold", raw)
		}
		if !printed[raw] {
			t.Errorf("%s is not in kTeleOut, so it would be folded and never printed", raw)
		}
	}
}

// TestPowerSwingRocmSpeaksTheSameSwingVocabulary holds the AMD power-swing image
// to the NVIDIA one's duty-cycle keys. Both are selected for ONE kind through
// imagesByVendor and parsed by ONE alias table, so a swing key spelled
// differently on AMD would land on a different canonical name and a mixed
// fleet's ramps would chart as two unrelated series. The one deliberate gap is
// swing_new_throttle_reasons: it renders a throttle-reason mask amdgpu does not
// publish (the AMD engine prints swing_new_throttle_events=n/a instead).
func TestPowerSwingRocmSpeaksTheSameSwingVocabulary(t *testing.T) {
	nvidia := emittedKeys(t, powerSwingDir, "power_swing.cu", "soak_core.cuh")
	amd := emittedKeys(t, powerSwingRocmDir, "power_swing_rocm.cc", "soak_core_rocm.h")

	notOnAMD := map[string]string{
		"swing_new_throttle_reasons": "labels a throttle-reason mask amdgpu does not publish",
	}
	amdSet := map[string]bool{}
	for _, k := range amd {
		amdSet[k] = true
	}
	swing := 0
	for _, k := range nvidia {
		if !strings.HasPrefix(k, "swing_") {
			continue
		}
		swing++
		if _, gap := notOnAMD[k]; gap {
			if amdSet[k] {
				t.Errorf("%s is declared absent on AMD but power-swing-rocm emits it; remove it from notOnAMD", k)
			}
			continue
		}
		if !amdSet[k] {
			t.Errorf("power-swing emits %s and power-swing-rocm does not: the two images for one kind "+
				"must report the same duty-cycle evidence under the same names", k)
		}
	}
	if swing == 0 {
		t.Fatal("found no swing_ key in the NVIDIA power-swing sources; the extraction no longer matches")
	}
	for _, k := range amd {
		if strings.HasPrefix(k, "swing_") && !containsString(nvidia, k) {
			t.Errorf("power-swing-rocm emits %s, which the NVIDIA image does not — a vendor-only swing "+
				"key is a series only half the fleet reports", k)
		}
	}

	// And the AMD vocabulary as a whole survives the parser: no rejected
	// names, no two keys collapsing onto one canonical name.
	byRaw := canonicalise(t, "power-swing", amd)
	owner := map[string]string{}
	for _, raw := range sortedKeys(byRaw) {
		name := byRaw[raw]
		if first, clash := owner[name]; clash {
			t.Errorf("power-swing-rocm: keys %q and %q both normalise to %q", first, raw, name)
		}
		owner[name] = raw
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestBothPowerSwingImagesShareTheRackBarrier holds the Group-scope start
// barrier to ONE implementation. Both power-swing images are dispatched for
// one Group test, and the ranks of a mixed group speak this protocol to each
// other, so a fix in one copy and not the other is two images that cannot
// rendezvous — or, worse, that agree on a start computed two ways. The
// generic guard in runners/sharedsource_test.go would also catch drift; this
// one names the pair, so deleting a copy fails rather than passes.
//
// Each image must also print the barrier's figures under the same names in
// its soak swing, so a Group result folds them whichever vendor ran.
func TestBothPowerSwingImagesShareTheRackBarrier(t *testing.T) {
	const name = "rack_barrier.h"
	a, err := os.ReadFile(filepath.Join(powerSwingDir, name))
	if err != nil {
		t.Fatalf("reading power-swing/%s: %v", name, err)
	}
	b, err := os.ReadFile(filepath.Join(powerSwingRocmDir, name))
	if err != nil {
		t.Fatalf("reading power-swing-rocm/%s: %v", name, err)
	}
	if string(a) != string(b) {
		t.Errorf("%s has drifted between runners/power-swing and runners/power-swing-rocm (%d vs %d bytes); "+
			"copy one over the other", name, len(a), len(b))
	}

	for _, c := range []struct {
		image string
		dir   string
		files []string
	}{
		{"power-swing (soak)", powerSwingDir, []string{"power_swing.cu"}},
		{"power-swing-rocm", powerSwingRocmDir, []string{"power_swing_rocm.cc"}},
	} {
		byRaw := canonicalise(t, "power-swing", emittedKeys(t, c.dir, c.files...))
		for _, want := range []string{"syncBarrierRanks", "syncBarrierSkewBoundMs", "syncBarrierClockOffsetMaxMs", "syncBarrierWaitMs"} {
			if !containsValue(byRaw, want) {
				t.Errorf("%s does not emit %q at Group scope", c.image, want)
			}
		}
	}
}

// TestEverySoakKindFailsOnUncorrectedEcc pins #950: every soak kind, on both
// vendors, judges the window's uncorrected ECC delta itself, as gpu-burn always
// has. thermal-soak and power-swing used to measure the counter and pass the
// node regardless, and no shipped profile gated it either.
//
// The rule lives in ecc_gate.h, which ecc_gate_test.cc exercises without a GPU;
// what cannot be compiled here is the CUDA or HIP main, so this reads each one
// and checks it hands the engine's own uncorrected delta to that rule, AFTER
// soak::run() and BEFORE the kind's final pass.
func TestEverySoakKindFailsOnUncorrectedEcc(t *testing.T) {
	for _, c := range []struct {
		kind, dir, main, call string
	}{
		{"thermal-soak", thermalSoakDir, "thermal_soak.cu",
			"eccgate::judge(m.eccKnown, m.eccUncorrected, eccgate::kNvidiaUncorrected"},
		{"power-swing", powerSwingDir, "power_swing.cu",
			"eccgate::judge(m.eccKnown, m.eccUncorrected, eccgate::kNvidiaUncorrected"},
		// ROCm's m.eccErrors is the ue + de delta, the uncorrected half
		// (soak_core_rocm.h prints it as ecc_uncorrected).
		{"thermal-soak-rocm", thermalSoakRocmDir, "thermal_soak_rocm.cc",
			"eccgate::judge(m.eccKnown, m.eccErrors, eccgate::kAmdUncorrectable"},
		{"power-swing-rocm", powerSwingRocmDir, "power_swing_rocm.cc",
			"eccgate::judge(m.eccKnown, m.eccErrors, eccgate::kAmdUncorrectable"},
	} {
		raw, err := os.ReadFile(filepath.Join(c.dir, c.main))
		if err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		src := string(raw)
		if !strings.Contains(src, `#include "ecc_gate.h"`) {
			t.Errorf("%s: %s does not include ecc_gate.h", c.kind, c.main)
		}
		at := strings.Index(src, c.call)
		if at < 0 {
			t.Errorf("%s: %s never calls %s…); an uncorrected ECC error during the window would pass the node", c.kind, c.main, c.call)
			continue
		}
		run := strings.LastIndex(src[:at], "soak::run(")
		pass := strings.LastIndex(src, "return soak::pass(kKeys)")
		if run < 0 || pass < at {
			t.Errorf("%s: the ECC verdict in %s must sit after soak::run() and before the final pass", c.kind, c.main)
		}
	}

	// The header the mains include must ship in each image.
	for _, dir := range []string{thermalSoakDir, powerSwingDir, thermalSoakRocmDir, powerSwingRocmDir} {
		df, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(df), "ecc_gate.h") {
			t.Errorf("%s/Dockerfile does not COPY ecc_gate.h, so the image would not build", dir)
		}
	}
}

// TestPowerSwingRocmPulseSpeaksThePulseVocabulary holds the AMD image's pulse
// mode (power-swing-rocm/pulse_train_rocm.h) to the CUDA one's. Both are one
// kind under one alias table, and a Group run may mix them, so every pulse key
// AMD prints must be one the NVIDIA image prints too, under a registered name.
// The gaps are the ones AMD cannot read the way NVML does, and they must be
// absent rather than zeroed: a profile gating them then fails closed on AMD.
func TestPowerSwingRocmPulseSpeaksThePulseVocabulary(t *testing.T) {
	nvidia := emittedKeys(t, powerSwingDir, "pulse_train.cuh")
	amd := emittedKeys(t, powerSwingRocmDir, "pulse_train_rocm.h")

	amdOnly := map[string]string{"gfx_target": "the AMD compute target, a label the soak engine already prints"}
	for _, k := range amd {
		if _, ok := amdOnly[k]; ok {
			continue
		}
		if !containsString(nvidia, k) {
			t.Errorf("power-swing-rocm pulse mode prints %s, which the CUDA pulse mode does not", k)
		}
	}
	for _, k := range nvidia {
		if !containsString(amd, k) {
			t.Errorf("the CUDA pulse mode prints %s and power-swing-rocm's does not", k)
		}
	}
	// What AMD cannot read the way NVML does is DECLARED n/a, never zeroed.
	src, err := os.ReadFile(filepath.Join(powerSwingRocmDir, "pulse_train_rocm.h"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"pulse_lost_devices", "pulse_hw_slowdown_events"} {
		if got := strings.Count(string(src), `"`+k+"="); got != 1 || !strings.Contains(string(src), `"`+k+`=n/a\n"`) {
			t.Errorf("pulse_train_rocm.h must print %s only as n/a (found %d prints)", k, got)
		}
	}
	for raw, name := range canonicalise(t, "power-swing", amd) {
		if _, ok := contract.Lookup(name); !ok {
			t.Errorf("power-swing-rocm pulse mode emits %q -> %q, which pkg/contract does not register", raw, name)
		}
	}
	// The rack-alignment figures (#686) are what the Group fold and the
	// operator line up with the shelf; both images must give them.
	for _, k := range []string{"pulse_onset_lag_ms", "pulse_window_start_unix_ms", "pulse_window_end_unix_ms", "pulse_power_peak_w"} {
		if !containsString(nvidia, k) || !containsString(amd, k) {
			t.Errorf("%s is not printed by both pulse modes", k)
		}
	}
}
