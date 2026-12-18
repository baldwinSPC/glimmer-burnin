// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// THE SOAK FAMILIES ON THE HOST HARNESS (hostharness_test.go).
//
// The CUDA soaks (thermal-soak, gpu-burn, power-swing) already run their NVML
// faults in soakharness_test.go; here they answer the cases that file leaves
// open: no device, a short allocation, no driver library, a kernel that never
// completes, a device that faults part-way through, and SIGTERM.
//
// The ROCm soaks (thermal-soak-rocm, gpu-burn-rocm, power-swing-rocm) read
// their telemetry from amdgpu's sysfs under BURNIN_SYSFS_ROOT: each case
// writes a card (amdCard) at the stand-in device's PCI address with the
// hwmon, clock, RAS and gpu_metrics files the case wants, so an unreadable or
// missing file is exactly what the engine meets on a node.
//
// A soak's floor is 15s, so every case that runs the load runs that long.
//
// THE TIMEOUT CASES END AT THE DISPATCHER'S DEADLINE, not at the engine's own
// hang watch (hang_watch.h). The stand-in's hang starts with the first device
// wait, and the first wait is setup's: the fill and reference kernels, before
// any load kernel is registered with the watch. A device that wedges there is
// ended by the pod's deadline — SIGTERM, then SIGKILL — and the case proves
// that what it had printed by then carries no measurand.

// soakHangDeadline is the dispatcher's deadline for a 15s soak that hung.
const soakHangDeadline = 25 * time.Second

func soakFamilyMeasurands(temp, power, throttle, tflops, iterations, miscompares string) []string {
	return []string{temp, power, throttle, tflops, iterations, miscompares, "sustained_clock_pct",
		"nonfinite_count", "ecc_errors"}
}

// interruptions are the cases every soak answers the same way, by marker.
//
// soakLoadLaunches is the launch count at which the stand-in runtime reports
// the load is running (CUDASHIM_LAUNCH_MARK).
const soakLoadLaunches = "64"

// killAfter is how long after the load starts the truncated-output case's
// SIGKILL lands. The CUDA engine prints a full measurement snapshot every progress interval (at least 5s) BY
// DESIGN (soak_core.cuh, emitMeasurement): a log cut off after one still parses
// into the soak so far, as an Error the operator retries, never a Pass. Those
// snapshots are evidence the runner gathered, not an Error it invented, so its
// kill lands before the first one, inside setup and the first windows; the
// ROCm engine prints no snapshot, and its kill lands well into the window.
func soakInterruptions(marker string, hip bool, killAfter time.Duration) []hostCase {
	// Both signals wait for the stand-in runtime to report that the runner has
	// issued soakLoadLaunches kernel launches (the setup issues a handful; the
	// load window issues them back to back), then land settle later: inside the
	// window, and (for the SIGKILL) before the first snapshot, however long the
	// host took to get there. The stand-in says so on stderr because the
	// runner's stdout is flushed only at its snapshots.
	running := `^cudashim: ` + soakLoadLaunches + ` kernel launches issued`
	return []hostCase{
		{
			id: caseNoDevice, name: "no device with a GPU allocated",
			env:  map[string]string{"FAKE_NVML_BUSES": ""},
			want: onlyError, marker: `^` + marker + `_ERROR: `,
		},
		{
			id: caseNoDevice, name: "no device and none allocated",
			env:  map[string]string{"FAKE_NVML_BUSES": "", "BURNIN_RESOURCE_LIMITS": unsetEnv},
			want: []runner.Verdict{runner.VerdictSkip}, marker: `^` + marker + `_SKIP: `,
		},
		{
			id: caseFewerDevices, name: "two GPUs allocated, one visible",
			env:  map[string]string{"BURNIN_RESOURCE_LIMITS": allocation(hip, 2)},
			want: errorOrFail, marker: `^` + marker + `_(ERROR|FAIL): `,
		},
		{
			id: caseToolNotFound, name: "no driver library on the node",
			env:  map[string]string{"CUDASHIM_DRIVER": "missing"},
			want: onlyError, marker: `^` + marker + `_ERROR: `,
		},
		{
			id: caseSIGTERM, name: "SIGTERM while the load runs",
			env:    map[string]string{"BURNIN_DURATION_SECONDS": "60", "CUDASHIM_LAUNCH_MARK": soakLoadLaunches},
			during: signalOnceRunning(running, 1500*time.Millisecond, sigterm),
			want:   onlyError,
		},
		{
			id: caseTimeout, name: "a kernel that never completes",
			env: map[string]string{"CUDASHIM_HANG": "1"}, deadline: soakHangDeadline,
			want: onlyError,
		},
		{
			// The OOM killer's SIGKILL: the record stops wherever the kill
			// landed, and what it holds by then must not read as a measurement.
			id: caseTruncatedOutput, name: "the record cut off by SIGKILL mid-window",
			env:    map[string]string{"BURNIN_DURATION_SECONDS": "60", "CUDASHIM_LAUNCH_MARK": soakLoadLaunches},
			during: signalOnceRunning(running, killAfter, os.Kill),
			want:   onlyError,
		},
		{
			id: caseFaultMidWindow, name: "the device faults part-way through the window",
			env:  map[string]string{"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "20"},
			want: []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: .*illegal memory access`,
		},
	}
}

// sigtermAfterSnapshot is the kubelet stopping the pod once the engine has
// printed at least one progress snapshot (the progress interval is 5s here).
// A snapshot is the soak so far, printed so a log cut off later still says
// how far it got; it is not the soak's measurement. The run is an Error, so
// pkg/runner.Parse must keep every key the snapshot printed out of the
// result's Metrics (they go to Partial, which no gate reads): the runner
// contract's "no measurand on an Error". marker proves the SIGTERM landed
// after a snapshot, so the case cannot pass by landing before one.
func sigtermAfterSnapshot(marker string, absent ...string) hostCase {
	return hostCase{
		id: caseSIGTERM, name: "SIGTERM after a progress snapshot",
		env:    map[string]string{"BURNIN_DURATION_SECONDS": "60"},
		during: signalOnceRunning(marker, 500*time.Millisecond, sigterm),
		want:   onlyError, marker: marker, absent: absent, progress: true,
	}
}

// pulseMeasurands are keys power-swing's pulse mode prints in every snapshot
// (emit in pulse_train.cuh and pulse_train_rocm.h) that a gate can read.
var pulseMeasurands = []string{"pulse_steps", "pulse_missed_steps", "pulse_cuda_errors", "soak_seconds"}

// pulseSIGTERMAfterSnapshot is sigtermAfterSnapshot for pulse mode.
func pulseSIGTERMAfterSnapshot() hostCase {
	c := sigtermAfterSnapshot(`^pulse_steps=`, pulseMeasurands...)
	c.name = "pulse mode: SIGTERM after a progress snapshot"
	c.env["BURNIN_POWER_SWING_MODE"] = "pulse"
	return c
}

// secondBus is a second stand-in device beside soakBus.
const secondBus = "0000:19:00.0"

// mixedECCCases are two-device boards whose devices do not agree about ECC.
// "n/a" says the node has no ECC subsystem and a count says the node's ECC
// delta, so either is printed only when EVERY device established it (the rule
// device_fold.h applies to every folded key). Each board here has one device
// that did not, so the ECC keys must be omitted, never n/a and never one
// device's count. The device faults mid-window so the run settles Fail with
// its measurement block printed.
func mixedECCCases(marker string) []hostCase {
	board := func(ecc, bus string) map[string]string {
		return map[string]string{"FAKE_NVML_BUSES": soakBus + "," + secondBus, "BURNIN_RESOURCE_LIMITS": "nvidia.com/gpu=2",
			"FAKE_NVML_ECC": ecc, "FAKE_NVML_ECC_BUS": bus,
			"CUDASHIM_FAULT": "illegal-address", "CUDASHIM_FAULT_AFTER": "40"}
	}
	eccKeys := []string{"ecc_errors", "ecc_corrected", "ecc_uncorrected"}
	return []hostCase{
		{
			id: caseCounterUnreadable, name: "device 0 has no ECC, device 1 has ECC",
			env: board("absent", soakBus), want: errorOrFail, marker: `^` + marker + `_(FAIL|ERROR): `,
			absent: eccKeys,
		},
		{
			id: caseCounterUnreadable, name: "device 0 has ECC, device 1 has none",
			env: board("absent", secondBus), want: errorOrFail, marker: `^` + marker + `_(FAIL|ERROR): `,
			absent: eccKeys,
		},
		{
			id: caseCounterUnreadable, name: "device 0 has ECC, device 1's ECC mode cannot be read",
			env: board("unknown", secondBus), want: errorOrFail, marker: `^` + marker + `_(FAIL|ERROR): `,
			absent: eccKeys,
		},
	}
}

func allocation(hip bool, n int) string {
	if hip {
		return "amd.com/gpu=" + string(rune('0'+n))
	}
	return "nvidia.com/gpu=" + string(rune('0'+n))
}

func init() {
	for _, r := range soakRunners {
		env := map[string]string{"BURNIN_DURATION_SECONDS": "15", "BURNIN_SOAK_MATRIX_N": "512",
			"BURNIN_SOAK_SAMPLE_INTERVAL_MS": "100", "BURNIN_SOAK_PROGRESS_INTERVAL_S": "5"}
		for k, v := range r.env {
			env[k] = v
		}
		iterations, miscompares := "iterations_completed", "miscompares"
		if r.dir == "gpu-burn" {
			iterations, miscompares = "iterations", "errors"
		}
		cases := append(soakInterruptions(r.marker, false, 2*time.Second),
			sigtermAfterSnapshot(`^snapshot_seq=`))
		if r.dir == "power-swing" {
			cases = append(cases, pulseSIGTERMAfterSnapshot())
		}
		cases = append(cases, mixedECCCases(r.marker)...)
		cases = append(cases, cudaPerDeviceReference(r.marker))
		cases = append(cases, soakNVLinkCases(r.marker)...)
		registerHostRunner(hostRunner{
			dir: r.dir, kind: r.kind, sources: []string{r.main}, env: env, cases: cases,
		}, soakFamilyMeasurands(r.temp, r.power, r.throttle, r.tflops, iterations, miscompares)...)
	}
}

// ---------------------------------------------------------------- ROCm ---

// rocmSoak is one ROCm soak image.
type rocmSoak struct {
	dir, main, marker                                      string
	temp, power, throttle, tflops, iterations, miscompares string
	env                                                    map[string]string
}

var rocmSoaks = []rocmSoak{
	{dir: "thermal-soak-rocm", main: "thermal_soak_rocm.cc", marker: "THERMAL_SOAK",
		temp: "peak_temp_c", power: "peak_power_w", throttle: "throttle_count", tflops: "sustained_throughput_tflops",
		iterations: "iterations_completed", miscompares: "miscompares"},
	{dir: "gpu-burn-rocm", main: "gpu_burn_rocm.cc", marker: "GPU_BURN",
		temp: "gpu_temp_c", power: "power_draw_w", throttle: "throttle_events", tflops: "tflops",
		iterations: "iterations", miscompares: "errors"},
	{dir: "power-swing-rocm", main: "power_swing_rocm.cc", marker: "POWER_SWING",
		temp: "peak_temp_c", power: "peak_power_w", throttle: "throttle_count", tflops: "sustained_throughput_tflops",
		iterations: "iterations_completed", miscompares: "miscompares",
		env: map[string]string{"BURNIN_POWER_SWING_ON_SECONDS": "1", "BURNIN_POWER_SWING_OFF_SECONDS": "1",
			"BURNIN_POWER_SWING_RAMP_WINDOW_S": "1"}},
}

// A card is a map of files under the PCI device, by relative path. A nil
// entry is left out; "" writes an empty file (a read that returns nothing, as
// a truncated or racing sysfs node does).

func str(s string) *string { return &s }

// healthyCard is a card every reader can read: hwmon edge and junction
// temperatures and power, the active clock level, and RAS counters at zero.
func healthyCard() map[string]*string {
	return map[string]*string{
		"vendor":                      str("0x1002\n"),
		"hwmon/hwmon0/temp1_label":    str("edge\n"),
		"hwmon/hwmon0/temp1_input":    str("60000\n"),
		"hwmon/hwmon0/temp2_label":    str("junction\n"),
		"hwmon/hwmon0/temp2_input":    str("70000\n"),
		"hwmon/hwmon0/temp3_label":    str("mem\n"),
		"hwmon/hwmon0/temp3_input":    str("65000\n"),
		"hwmon/hwmon0/power1_average": str("300000000\n"),
		"pp_dpm_sclk":                 str("0: 500Mhz\n1: 2100Mhz *\n"),
		"hwmon/hwmon0/pwm1":           str("128\n"),
		"pp_dpm_fclk":                 str("0: 1200Mhz\n1: 1600Mhz *\n"),
		"pp_dpm_socclk":               str("0: 500Mhz *\n1: 1143Mhz\n"),
		"ras/umc_err_count":           str("ue: 0\nce: 0\n"),
		"ras/gfx_err_count":           str("ue: 0\nce: 0\n"),
		"ras/gpu_vram_bad_pages":      str(""),
	}
}

// with returns the healthy card with the given files replaced (nil removes).
func with(over map[string]*string) map[string]*string {
	card := healthyCard()
	for k, v := range over {
		if v == nil {
			delete(card, k)
			continue
		}
		card[k] = v
	}
	return card
}

// amdCard writes card at the stand-in device's address, as real sysfs lays
// it out: class/drm/card0 → the PCI device's drm/card0, whose device entry
// leads back to the PCI device. It returns a setup for a hostCase.
func amdCard(card map[string]*string) func(*testing.T, *caseDirs) {
	return amdCardsAt(card, soakBus)
}

// amdCardsAt is amdCard for a board: the same card at each address, as
// card0, card1, … in the order given.
func amdCardsAt(card map[string]*string, buses ...string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		t.Helper()
		sys := filepath.Join(c.dir, "sys")
		if err := os.MkdirAll(filepath.Join(sys, "class", "drm"), 0o755); err != nil {
			t.Fatal(err)
		}
		for i, bus := range buses {
			name := "card" + strconv.Itoa(i)
			dev := filepath.Join(sys, "bus", "pci", "devices", bus)
			for rel, body := range card {
				if body == nil {
					continue
				}
				writeFile(t, filepath.Join(dev, rel), *body)
			}
			if err := os.MkdirAll(filepath.Join(dev, "drm", name), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join("..", ".."), filepath.Join(dev, "drm", name, "device")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join("..", "..", "bus", "pci", "devices", bus, "drm", name),
				filepath.Join(sys, "class", "drm", name)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// amdFatalLine is a kernel-log record kmsg/kernsig_table.h classes as a fatal
// amdgpu event on the device under test.
const amdFatalLine = "amdgpu " + soakBus + ": amdgpu: GPU reset begin!"

// fatalAmdgpuAfter appends amdFatalLine to the case's kernel log d into the
// run, as the kernel would while the load runs.
func fatalAmdgpuAfter(d time.Duration) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, _ *os.Process) {
		time.Sleep(d)
		appendLine(filepath.Join(c.dir, "kmsg"), "3,1,1000,-;"+amdFatalLine)
	}
}

func rocmSoakCases(r rocmSoak) []hostCase {
	healthy := amdCard(healthyCard())
	cases := soakInterruptions(r.marker, true, 3*time.Second)
	for i := range cases {
		cases[i].setup = healthy
	}
	m := r.marker
	cases = append(cases,
		hostCase{
			id: caseTelemetryMissing, name: "no amdgpu card in sysfs",
			setup:  func(t *testing.T, c *caseDirs) { c.mkdir(t, "sys/class/drm") },
			during: fatalAmdgpuAfter(4 * time.Second),
			want:   errorOrFail, absent: []string{r.temp, r.power},
		},
		hostCase{
			id: caseTelemetryMissing, name: "a card with no hwmon",
			setup: amdCard(with(map[string]*string{"hwmon/hwmon0/temp1_label": nil, "hwmon/hwmon0/temp1_input": nil,
				"hwmon/hwmon0/temp2_label": nil, "hwmon/hwmon0/temp2_input": nil, "hwmon/hwmon0/temp3_label": nil,
				"hwmon/hwmon0/temp3_input": nil, "hwmon/hwmon0/power1_average": nil})),
			during: fatalAmdgpuAfter(4 * time.Second),
			want:   errorOrFail, absent: []string{r.temp, r.power},
		},
		hostCase{
			id: caseCounterUnreadable, name: "temperature and power read back empty",
			setup: amdCard(with(map[string]*string{"hwmon/hwmon0/temp1_input": str(""),
				"hwmon/hwmon0/temp2_input": str(""), "hwmon/hwmon0/temp3_input": str(""),
				"hwmon/hwmon0/power1_average": str("")})),
			during: fatalAmdgpuAfter(4 * time.Second),
			want:   errorOrFail, absent: []string{r.temp, r.power},
		},
		hostCase{
			id: caseCounterUnreadable, name: "the RAS counters cannot be parsed",
			setup:  amdCard(with(map[string]*string{"ras/umc_err_count": str("garbage\n")})),
			during: fatalAmdgpuAfter(4 * time.Second),
			want:   errorOrFail, absent: []string{"ecc_errors"},
		},
		hostCase{
			id: caseCounterUnreadable, name: "the clock ladder reads back cut short",
			setup:  amdCard(with(map[string]*string{"pp_dpm_sclk": str("0: 500M")})),
			during: fatalAmdgpuAfter(4 * time.Second),
			want:   errorOrFail, absent: []string{"sustained_clock_pct"},
		},
		hostCase{
			// Four bytes of a gpu_metrics header and nothing after it: a
			// throttle status nobody could read is omitted, never 0 or n/a.
			id: caseCounterUnreadable, name: "gpu_metrics is a truncated blob",
			setup:  amdCard(with(map[string]*string{"gpu_metrics": str("\x60\x00\x01")})),
			during: fatalAmdgpuAfter(4 * time.Second),
			want:   errorOrFail, absent: []string{r.throttle},
		},
		hostCase{
			id: caseFaultMidWindow, name: "a fatal amdgpu kernel-log event on the device under test",
			setup: healthy, during: fatalAmdgpuAfter(4 * time.Second),
			want: []runner.Verdict{runner.VerdictFail}, marker: `^` + m + `_FAIL: .*fatal kernel-log`,
		},
		hostCase{
			id: caseFaultMidWindow, name: "an uncorrectable ECC error from the runtime",
			setup: healthy,
			env:   map[string]string{"CUDASHIM_FAULT": "ecc", "CUDASHIM_FAULT_AFTER": "20"},
			want:  []runner.Verdict{runner.VerdictFail}, marker: `^` + m + `_FAIL: `,
		},
		hostCase{
			id: caseFaultMidWindow, name: "an uncorrected RAS count rises during the window",
			setup:  healthy,
			during: soakRASRiseAfter(4 * time.Second),
			want:   []runner.Verdict{runner.VerdictFail}, marker: `^` + m + `_FAIL: `,
			// The #663 evidence beside it: the card's fan and fclk/socclk
			// ladders are read and reported.
			positive: []string{"ecc_errors", "peak_fan_speed_pct", "fclkMinMHz", "fclkRatedMHz", "socclkMinMHz", "socclkRatedMHz"},
		},
	)
	if r.dir == "power-swing-rocm" {
		// The ROCm soak engine reports once, at the end (soak_core_rocm.h
		// report), so only pulse mode prints a snapshot to be SIGTERMed after.
		c := pulseSIGTERMAfterSnapshot()
		c.setup = healthy
		cases = append(cases, c)
	}
	if r.dir == "thermal-soak-rocm" {
		// The gate this kind exists for: a junction over its class ceiling
		// (thermal_ceiling.h; gfx942's is 100C) fails the soak.
		cases = append(cases, hostCase{
			id: caseFaultMidWindow, name: "the junction runs over its class ceiling",
			setup: amdCard(with(map[string]*string{"hwmon/hwmon0/temp2_input": str("110000\n")})),
			want:  []runner.Verdict{runner.VerdictFail}, marker: `^THERMAL_SOAK_FAIL: .*ceiling`,
		})
	}
	return cases
}

// rasRiseAfter raises the UMC block's uncorrected count d into the run.
func soakRASRiseAfter(d time.Duration) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, _ *os.Process) {
		time.Sleep(d)
		p := filepath.Join(c.dir, "sys", "bus", "pci", "devices", soakBus, "ras", "umc_err_count")
		_ = os.WriteFile(p, []byte("ue: 2\nce: 0\n"), 0o600)
	}
}

func init() {
	for _, r := range rocmSoaks {
		env := map[string]string{"BURNIN_DURATION_SECONDS": "15", "BURNIN_SOAK_MATRIX_N": "512",
			"BURNIN_SOAK_SAMPLE_INTERVAL_MS": "100", "BURNIN_SOAK_PROGRESS_INTERVAL_S": "5",
			"BURNIN_SYSFS_ROOT": "{dir}/sys"}
		for k, v := range r.env {
			env[k] = v
		}
		registerHostRunner(hostRunner{
			dir: r.dir, kind: strings.TrimSuffix(r.dir, "-rocm"), sources: []string{r.main}, hip: true, env: env,
			// The image bakes in its offload list; the stand-in device is gfx942.
			defines:   []string{`BURNIN_BUILT_TARGETS="gfx942"`},
			shimExtra: rocmSoakShimExtra,
			cases:     append(rocmSoakCases(r), rocmPerDeviceReference(r.marker)),
		}, soakFamilyMeasurands(r.temp, r.power, r.throttle, r.tflops, r.iterations, r.miscompares)...)
	}
}

// rocmSoakShimExtra is the HIP device-side vocabulary the ROCm soak kernels
// name: compiled, never run.
const rocmSoakShimExtra = `#pragma once
inline long long wall_clock64() { return 0; }
enum { hipDeviceAttributeWallClockRate = 1 };
inline int hipDeviceGetAttribute(int *v, int attr, int d) {
  if (int e = cudashim::gate()) return e;
  if (!cudashim::validDevice(d)) return cudaErrorInvalidDevice;
  *v = attr == hipDeviceAttributeWallClockRate ? 100000 : 0;
  return cudaSuccess;
}
`
