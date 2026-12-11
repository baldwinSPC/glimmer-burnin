package simdevice

import (
	"fmt"
	"strings"
)

// SimulatedKinds are the TestKinds Stdout can speak for.
var SimulatedKinds = []string{"thermal-soak"}

// Stdout is what a device runner of the given kind would print on this node,
// and the exit code it would return. Every value in it is SYNTHESISED: the
// vocabulary is the runner's (pinned to a real capture by a test), the
// numbers are not measurements of anything.
//
// The runner's own decision is mirrored, because the dispatchers judge the
// exit code and the metrics together: thermal-soak fails itself on throttle
// events or a sustained clock under its floor, and passes a board that is
// one device short, because a runner cannot know how many devices the node
// was supposed to have — that is the profile's deviceCount gate.
func (n *Node) Stdout(kind string) (string, int, error) {
	switch kind {
	case "thermal-soak":
		return n.thermalSoak()
	}
	return "", 0, fmt.Errorf("simdevice: no simulated output for kind %q (have %v)", kind, SimulatedKinds)
}

// Thermal-soak's default sustained-clock floor, which its runner fails under.
const thermalSoakClockFloorPct = 60.0

func (n *Node) thermalSoak() (string, int, error) {
	var b strings.Builder
	kv := func(k string, v any) { fmt.Fprintf(&b, "%s=%v\n", k, v) }

	nvidia := n.Part.VendorID == VendorNVIDIA
	buses := n.VisibleBuses()
	visible := len(buses)
	if visible == 0 {
		// device_fold.h's plan: nothing visible is a Skip, declared, before any
		// metric is measured.
		return "THERMAL_SOAK_SKIP: no accelerator is visible to this container\n", 2, nil
	}

	clock, temp, throttle := 97.50, 74.0, 0
	if n.Has(Throttle) {
		clock, temp, throttle = 52.25, 92.0, 37
	}

	kv("clock_floor_pct", fmt.Sprintf("%.2f", thermalSoakClockFloorPct))
	kv("duration_requested_s", 60)
	kv("gpu_name", n.Part.Model)
	if nvidia {
		kv("driver_version", "580.82.09")
		kv("compute_cap", n.Part.ComputeCap())
	} else {
		kv("gfx_target", n.Part.Arch)
	}
	kv("pci_bus_id", strings.ToUpper(buses[0]))
	kv("soak_seconds", "60.00")
	kv("iterations_completed", 404*visible)
	kv("miscompares", 0)
	kv("sdc_detections", 0)
	kv("nonfinite_count", 0)
	kv("sustained_throughput_tflops", "7.594")
	kv("sustained_clock_pct", fmt.Sprintf("%.2f", clock))
	kv("peak_temp_c", fmt.Sprintf("%.1f", temp))
	kv("mean_temp_c", fmt.Sprintf("%.1f", temp-4))
	kv("peak_power_w", "88.39")
	// The ROCm soak has no throttle counter and no ECC counter and declares
	// both unmeasurable; so does an NVIDIA part whose NVML has no ECC.
	if nvidia {
		kv("throttle_count", throttle)
		kv("power_cap_events", 0)
	} else {
		kv("throttle_count", "n/a")
	}
	switch {
	case !nvidia || !n.Part.ECC:
		kv("ecc_errors", "n/a")
	case n.Has(ECCUncorrected):
		kv("ecc_errors", 2)
	default:
		kv("ecc_errors", 0)
	}
	kv("xid_source", "none")
	kv("xid_windows_watched", 0)

	// device_fold.h's printFold bookkeeping.
	kv("device_count", visible)
	kv("devices_visible", visible)
	kv("device_window_s", 60)
	kv("device_concurrency", "all")
	worst := visible - 1
	kv("worst_device_index", worst)
	kv("worst_device_pci_bus_id", strings.ToUpper(buses[worst]))
	kv("device_homogeneous", "true")
	if visible > 1 {
		kv("sustainedClockSpreadPct", "0.40")
	} else {
		kv("sustainedClockSpreadPct", "n/a")
	}

	switch {
	case nvidia && throttle > 0:
		fmt.Fprintf(&b, "THERMAL_SOAK_FAIL: %d throttle event(s) during the soak\n", throttle)
		return b.String(), 1, nil
	case clock < thermalSoakClockFloorPct:
		fmt.Fprintf(&b, "THERMAL_SOAK_FAIL: sustained clock %.2f%% is under the %.0f%% floor\n", clock, thermalSoakClockFloorPct)
		return b.String(), 1, nil
	}
	b.WriteString("THERMAL_SOAK_PASS\n")
	return b.String(), 0, nil
}
