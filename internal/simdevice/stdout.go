package simdevice

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Runner is one device-runner image, as far as its stdout goes: the marker
// prefix it settles with, and its device-fold table — the keys device_fold.h
// folds across every device, in the runner's own spelling. A test holds Fold to
// the kDeviceFold table in the runner's source.
type Runner struct {
	// Dir is the runner's directory under runners/, and Source the file
	// holding its fold table (empty where the runner has none).
	Dir, Source string
	Marker      string
	Fold        []string
	// Unmeasurable are keys this image always declares n/a (the ROCm soak has
	// no throttle or ECC counter to read).
	Unmeasurable []string
	// FailsOnThrottle mirrors a runner that judges its own clock floor or
	// throttle count; FailsOnECC one that fails itself on an ECC count.
	FailsOnThrottle, FailsOnECC bool
	// KernelMajor and ScopeMajors mirror an image's arch gate (arch_match.h):
	// the compute-capability major whose kernel the image carries
	// (kKernelFamilyMajor) and the majors the test applies to at all
	// (scopeOf). A part outside ScopeMajors is a Skip, exit 2; one in scope
	// whose kernel the image lacks is an Error, exit 3, UNJUDGED. Zero and nil
	// mean the image has no such gate. A test holds both to the source.
	KernelMajor int
	ScopeMajors []int
	// Spreads are the peer spreads the image prints, in its own order: its
	// devices::SpreadSpec table (held to the source by a test), read from
	// SpreadSource where that is not Source (the soak engines print theirs
	// from the shared soak_core.cuh / soak_core_rocm.h).
	Spreads      []Spread
	SpreadSource string
}

// Spread is one peer spread a runner prints: Key is printed as
// (hi − lo) / hi × 100 over the per-device values of Of, the way
// device_fold.h's spreadOf computes it. Absolute mirrors SpreadSpec's
// absoluteFigure (n/a on a heterogeneous board, which no simulated node is).
// Literal is a spread the runner prints itself rather than through a
// SpreadSpec table (p2p_soak.h's link spreads); an empty Of is a spread over
// time windows, which simulated windows never have. Unreported says why a
// spread in the table never reaches stdout on real hardware either, and is
// then never printed here.
type Spread struct {
	Key, Of    string
	Absolute   bool
	Literal    bool
	Unreported string
}

// soakSpreads is the soak engines' SpreadSpec table, the same in
// soak_core.cuh and soak_core_rocm.h.
var soakSpreads = []Spread{{Key: "sustainedClockSpreadPct", Of: "sustained_clock_pct"}}

// Covers reports whether the image's kernel runs on part p at all.
func (r *Runner) Covers(p Part) bool {
	return r.KernelMajor == 0 || p.ccMajor() == r.KernelMajor
}

// GatePhase is the phase the runner's arch gate settles part p as, when the
// gate stops it: "Skipped" or "Error". gated is false where the image runs.
func (r *Runner) GatePhase(p Part) (phase string, gated bool) {
	_, code, ok := r.gate(p)
	switch {
	case ok:
		return "", false
	case code == 2:
		return "Skipped", true
	}
	return "Error", true
}

// gate is the runner's own arch decision on part p, before anything is
// measured: the marker line and exit code it leaves with, or ok.
func (r *Runner) gate(p Part) (line string, code int, ok bool) {
	if r.ScopeMajors != nil && !slices.Contains(r.ScopeMajors, p.ccMajor()) {
		return fmt.Sprintf("%s_SKIP: this part reports compute capability %s, which the test does not apply to; "+
			"the part is NOT failed\n", r.Marker, p.ComputeCap()), 2, false
	}
	if !r.Covers(p) {
		return fmt.Sprintf("%s_ERROR: this part reports compute capability %s, which this image's kernel "+
			"(SM%dx) does not implement; nothing was launched and the hardware is UNJUDGED\n",
			r.Marker, p.ComputeCap(), r.KernelMajor), 3, false
	}
	return "", 0, true
}

// DeviceKind is one device-runner TestKind and its image per vendor.
type DeviceKind struct {
	Kind        contract.TestKind
	NVIDIA, AMD *Runner
	// Alt are further images of the same kind that a profile selects by
	// spec.runner.image for parts the primary image does not target (the
	// Blackwell 10.x compute-smoke image). Each shares its vendor's primary
	// marker and fold, so Stdout speaks for it unchanged; the tests hold its
	// fold table to its own source all the same.
	Alt []*Runner
	// PeerKeys are n/a with fewer than two devices: there is no peer path.
	PeerKeys []string
	// PeersOnly is a kind with nothing to measure on one device: p2p_soak.h
	// skips it before measuring anything.
	PeersOnly bool
}

// DeviceKinds is every TestKind whose runner measures accelerators device by
// device (runners/devicefold_test.go's CONVERTED set). Stdout speaks for each.
var DeviceKinds = []DeviceKind{
	{Kind: contract.KindThermalSoak,
		NVIDIA: &Runner{Dir: "thermal-soak", Source: "thermal_soak.cu", Marker: "THERMAL_SOAK", FailsOnThrottle: true,
			// ecc_gate.h in main(), as gpu-burn (soakharness_test.go drives both).
			FailsOnECC: true,
			Spreads:    soakSpreads, SpreadSource: "soak_core.cuh",
			Fold: []string{"sustained_clock_pct", "sustained_throughput_tflops", "peak_temp_c", "peak_power_w",
				"throttle_count", "miscompares", "nonfinite_count", "ecc_errors", "ecc_corrected", "ecc_uncorrected"}},
		AMD: &Runner{Dir: "thermal-soak-rocm", Source: "thermal_soak_rocm.cc", Marker: "THERMAL_SOAK", FailsOnThrottle: true,
			Spreads: soakSpreads, SpreadSource: "soak_core_rocm.h",
			Fold: []string{"sustained_clock_pct", "sustained_throughput_tflops", "peak_temp_c", "temp_junction_max_c",
				"temp_mem_max_c", "peak_power_w", "miscompares", "nonfinite_count"},
			Unmeasurable: []string{"throttle_count", "ecc_errors"}},
	},
	{Kind: contract.KindGPUBurn,
		// Correctness only: temperature and clock are thermal-soak's verdict.
		NVIDIA: &Runner{Dir: "gpu-burn", Source: "gpu_burn.cu", Marker: "GPU_BURN", FailsOnECC: true,
			Spreads: soakSpreads, SpreadSource: "soak_core.cuh",
			Fold: []string{"sustained_clock_pct", "tflops", "gpu_temp_c", "power_draw_w", "throttle_events",
				"errors", "nonfinite_count", "ecc_errors", "ecc_corrected", "ecc_uncorrected"}},
		AMD: &Runner{Dir: "gpu-burn-rocm", Source: "gpu_burn_rocm.cc", Marker: "GPU_BURN",
			Spreads: soakSpreads, SpreadSource: "soak_core_rocm.h",
			Fold: []string{"sustained_clock_pct", "tflops", "gpu_temp_c", "power_draw_w", "errors", "nonfinite_count"}},
	},
	{Kind: contract.KindPowerSwing,
		NVIDIA: &Runner{Dir: "power-swing", Source: "power_swing.cu", Marker: "POWER_SWING",
			// main() fails on an uncorrected ECC count but leaves a throttle to a
			// gate (soakharness_test.go drives both).
			FailsOnECC: true,
			Spreads:    soakSpreads, SpreadSource: "soak_core.cuh",
			Fold: []string{"sustained_clock_pct", "sustained_throughput_tflops", "peak_temp_c", "peak_power_w",
				"throttle_count", "miscompares", "nonfinite_count", "ecc_errors", "ecc_corrected", "ecc_uncorrected", "swing_transitions",
				"swing_worst_post_ramp_clock_pct", "swing_peak_ramp_power_w", "swing_new_throttle_events",
				"sync_steps", "sync_step_lag_max_ms", "sync_step_lag_mean_ms"}},
		AMD: &Runner{Dir: "power-swing-rocm", Source: "power_swing_rocm.cc", Marker: "POWER_SWING",
			Spreads: soakSpreads, SpreadSource: "soak_core_rocm.h",
			Fold: []string{"sustained_clock_pct", "sustained_throughput_tflops", "peak_temp_c", "peak_power_w",
				"miscompares", "nonfinite_count", "swing_transitions", "swing_worst_post_ramp_clock_pct",
				"swing_peak_ramp_power_w"}},
	},
	{Kind: contract.KindClockProbe,
		NVIDIA: &Runner{Dir: "clockprobe", Source: "clockprobe.cu", Marker: "CLOCKPROBE", FailsOnThrottle: true,
			Spreads: []Spread{{Key: "sustainedClockSpreadPct", Of: "sustained_clock_pct"},
				{Key: "fmaThroughputSpreadPct", Of: "sustained_fma_throughput_tflops", Absolute: true}},
			Fold: []string{"sustained_clock_pct", "min_sm_clock_pct", "gpu_temp_c", "throttled_samples", "throttle_events",
				"power_limit_catalog_pct", "sm_clock_catalog_pct", "mem_clock_catalog_pct", "mem_clock_pct",
				"sm_app_clock_default_pct", "mem_app_clock_default_pct"}},
		AMD: &Runner{Dir: "clockprobe-rocm", Source: "clockprobe_rocm.cc", Marker: "CLOCKPROBE", FailsOnThrottle: true,
			Spreads: soakSpreads,
			Fold: []string{"sustained_clock_pct", "min_sm_clock_pct", "gpu_temp_c", "power_limit_catalog_pct",
				"sm_clock_catalog_pct", "mem_clock_catalog_pct", "mem_clock_pct", "power_limit_ratio_pct"}},
	},
	{Kind: contract.KindComputeSmoke,
		NVIDIA: &Runner{Dir: "compute-smoke", Source: "fp4_smoke.cu", Marker: "FP4_GEMM",
			Fold: []string{"nonfinite_count", "max_abs_error"}, KernelMajor: 12, ScopeMajors: []int{12, 10}},
		AMD: &Runner{Dir: "compute-smoke-rocm", Source: "compute_smoke_rocm.cc", Marker: "WMMA_GEMM",
			Fold: []string{"nonfinite_count", "max_abs_error"}},
		Alt: []*Runner{{Dir: "compute-smoke-sm10x", Source: "fp4_smoke.cu", Marker: "FP4_GEMM",
			Fold: []string{"nonfinite_count", "max_abs_error"}, KernelMajor: 10, ScopeMajors: []int{12, 10}}},
	},
	{Kind: contract.KindGemmSweep,
		NVIDIA: &Runner{Dir: "gemm-sweep", Source: "gemm_sweep.cu", Marker: "GEMM_SWEEP", Spreads: gemmSpreads,
			Fold: []string{"nonfinite_count", "max_abs_error", "max_relative_error", "achieved_tflops", "total_kernel_ms",
				"gemm_iterations", "wall_tflops", "kernel_duty_pct", "samples_taken", "throttled_samples",
				"throttle_events", "power_cap_samples", "sm_clock_mhz", "gpu_temp_c", "power_draw_w",
				"enforced_power_limit_w"}},
		// The SM10x build of the same source (#651). Neither image has an
		// image-wide arch gate: the kernel family is gated per precision cell
		// (fp4/fp8), and bf16/fp16/fp64 run on any part, so a profile selects
		// it by spec.runner.image rather than RunnerFor.
		Alt: []*Runner{{Dir: "gemm-sweep-sm10x", Source: "gemm_sweep.cu", Marker: "GEMM_SWEEP", Spreads: gemmSpreads,
			Fold: []string{"nonfinite_count", "max_abs_error", "max_relative_error", "achieved_tflops", "total_kernel_ms",
				"gemm_iterations", "wall_tflops", "kernel_duty_pct", "samples_taken", "throttled_samples",
				"throttle_events", "power_cap_samples", "sm_clock_mhz", "gpu_temp_c", "power_draw_w",
				"enforced_power_limit_w"}}},
		AMD: &Runner{Dir: "gemm-sweep-rocm", Source: "gemm_sweep_rocm.cc", Marker: "GEMM_SWEEP", Spreads: gemmSpreads,
			Fold: []string{"nonfinite_count", "max_abs_error", "max_relative_error", "achieved_tflops", "total_kernel_ms",
				"gemm_iterations", "sm_clock_mhz", "gpu_temp_c", "power_draw_w", "enforced_power_limit_w"}},
	},
	{Kind: contract.KindVRAMPattern,
		NVIDIA: &Runner{Dir: "vram-pattern", Source: "vram_pattern.cu", Marker: "VRAM_PATTERN",
			Fold: []string{"vram_miscompares", "vram_bit_flips", "vram_faulty_ranges", "vram_coverage_pct",
				"vram_tested_gb", "vram_pattern_rounds"}},
		AMD: &Runner{Dir: "vram-pattern-rocm", Source: "vram_pattern_rocm.cc", Marker: "VRAM_PATTERN",
			Fold: []string{"vram_miscompares", "vram_bit_flips", "vram_faulty_ranges", "vram_coverage_pct",
				"vram_tested_gb", "vram_pattern_rounds"}},
	},
	{Kind: contract.KindPCIeLinkSoak,
		NVIDIA: &Runner{Dir: "pcie-link-soak", Source: "pcie_link_soak.cu", Marker: "PCIE_LINK_SOAK",
			Fold: pcieLinkSoakFold},
		AMD: &Runner{Dir: "pcie-link-soak-rocm", Source: "pcie_link_soak_rocm.cc", Marker: "PCIE_LINK_SOAK",
			Fold: pcieLinkSoakFold},
	},
	{Kind: contract.KindGPUDirectStorage,
		// NVIDIA only: the AMD equivalent (hipFile) is later work.
		NVIDIA: &Runner{Dir: "gpudirect-storage", Source: "gpudirect_storage.cu", Marker: "GPUDIRECT_STORAGE",
			Fold: []string{"gds_write_bandwidth_gbs", "gds_read_bandwidth_gbs", "gds_write_latency_us",
				"gds_write_p99_latency_us", "gds_read_latency_us", "gds_read_p99_latency_us", "gds_miscompares",
				"gds_host_miscompares", "gds_io_errors", "gds_verified_gb", "gds_passes"}},
	},
	{Kind: contract.KindP2PLinkSoak,
		// The engine and its fold table are p2p_soak.h, one copy in runners/common.
		NVIDIA: &Runner{Dir: "p2p-link-soak", Source: "p2p_soak.h", Marker: "P2P_LINK_SOAK", Fold: p2pLinkSoakFold,
			Spreads: p2pLinkSoakSpreads},
		AMD: &Runner{Dir: "p2p-link-soak-rocm", Source: "p2p_soak.h", Marker: "P2P_LINK_SOAK", Fold: p2pLinkSoakFold,
			Spreads: p2pLinkSoakSpreads},
		// Every key is a peer link's: one device has none, and the engine
		// skips it.
		PeerKeys: p2pLinkSoakFold, PeersOnly: true,
	},
	{Kind: contract.KindMemoryBW,
		// nvbandwidth iterates the devices itself, so the CUDA image has no
		// fold table; its keys are memory_bw.cc's kCases.
		NVIDIA: &Runner{Dir: "memory-bw", Marker: "MEMORY_BW",
			Fold: []string{"h2d_bandwidth_gbs", "d2h_bandwidth_gbs", "d2d_bandwidth_gbs",
				"peer_read_bandwidth_gbs", "peer_write_bandwidth_gbs"}},
		AMD: &Runner{Dir: "memory-bw-rocm", Source: "memory_bw_rocm.cc", Marker: "MEMORY_BW",
			Spreads: []Spread{{Key: "hostToDeviceBandwidthSpreadPct", Of: "h2d_bandwidth_gbs", Absolute: true}},
			Fold:    []string{"h2d_bandwidth_gbs", "d2h_bandwidth_gbs", "d2d_bandwidth_gbs", "memory_bandwidth_gbs"}},
		PeerKeys: []string{"peer_read_bandwidth_gbs", "peer_write_bandwidth_gbs"},
	},
}

// pcieLinkSoakFold is pcie-link-soak's kDeviceFold, the same in both images.
var pcieLinkSoakFold = []string{"pcie_bandwidth_min_gbs", "pcie_h2d_min_gbs", "pcie_d2h_min_gbs",
	"pcie_h2d_mean_gbs", "pcie_d2h_mean_gbs", "pcie_bandwidth_drift_pct", "pcie_copy_miscompares",
	"pcie_link_downgrades", "pcie_link_degraded_samples", "pcie_link_samples", "pcie_aer_correctable",
	"pcie_aer_correctable_per_hour", "pcie_aer_uncorrectable"}

// gemmSpreads is both gemm-sweep images' SpreadSpec table.
var gemmSpreads = []Spread{{Key: "gemmThroughputSpreadPct", Of: "achieved_tflops", Absolute: true}}

// p2pLinkSoakSpreads are the spreads p2p_soak.h prints itself: across the
// links' worst-window floors, and across one link's windows over time.
var p2pLinkSoakSpreads = []Spread{
	{Key: "p2p_link_bandwidth_spread_pct", Of: "p2p_link_min_bandwidth_gbs", Literal: true},
	{Key: "p2p_link_window_spread_pct", Literal: true},
}

// p2pLinkSoakFold is p2p_soak.h's kDeviceFold.
var p2pLinkSoakFold = []string{"p2p_link_min_bandwidth_gbs", "p2p_miscompares", "p2p_link_errors",
	"p2p_link_uncorrected_errors", "p2p_active_links_min"}

// Runners is every image of this kind: the primary image per vendor, then Alt.
func (k DeviceKind) Runners() []*Runner {
	var out []*Runner
	for _, r := range append([]*Runner{k.NVIDIA, k.AMD}, k.Alt...) {
		if r != nil {
			out = append(out, r)
		}
	}
	return out
}

// DeviceKindFor returns the entry for kind.
func DeviceKindFor(kind contract.TestKind) (DeviceKind, bool) {
	for _, k := range DeviceKinds {
		if k.Kind == kind {
			return k, true
		}
	}
	return DeviceKind{}, false
}

// RunnerFor is the image of this kind a profile for part p names, or nil where
// the vendor has none: the vendor's primary image, unless its kernel does not
// cover p and an Alt image's does (a fleet's spec.runner.image per SKU).
func (k DeviceKind) RunnerFor(p Part) *Runner {
	if p.VendorID == VendorAMD {
		return k.AMD
	}
	if k.NVIDIA != nil && !k.NVIDIA.Covers(p) {
		for _, alt := range k.Alt {
			if alt.Covers(p) {
				return alt
			}
		}
	}
	return k.NVIDIA
}

// Stdout is what a device runner of the given kind would print on this node,
// and the exit code it would return. Every value in it is SYNTHESISED: the keys
// are the runner's own (its fold table, held to its source by a test), and each
// value is chosen from the unit pkg/contract registers for the key's canonical
// name. No number in it was measured.
//
// The runner's own decision is mirrored: a runner that judges clocks fails on a
// throttled board, and one that gates ECC fails on an ECC count. A board one
// device short PASSES here, because a runner cannot know how many devices the
// node was meant to have; the profile's deviceCount gate and the bare-metal
// bus check say that.
func (n *Node) Stdout(kind string) (string, int, error) {
	k, ok := DeviceKindFor(contract.TestKind(kind))
	if !ok {
		return "", 0, fmt.Errorf("simdevice: %q is not a device-runner kind", kind)
	}
	r := k.RunnerFor(n.Part)
	if r == nil {
		return "", 0, fmt.Errorf("simdevice: %s has no %s image", kind, n.Part.Vendor())
	}

	buses := n.VisibleBuses()
	visible := len(buses)
	if visible == 0 {
		// device_fold.h's plan: nothing visible is a Skip, declared before
		// anything is measured.
		return r.Marker + "_SKIP: no accelerator is visible to this container\n", 2, nil
	}

	var b strings.Builder
	kv := func(k string, v any) { fmt.Fprintf(&b, "%s=%v\n", k, v) }

	kv("gpu_name", n.Part.Model)
	if n.Part.VendorID == VendorNVIDIA {
		kv("driver_version", "580.82.09")
		kv("compute_cap", n.Part.ComputeCap())
	} else {
		kv("gfx_target", n.Part.Arch)
	}
	kv("pci_bus_id", strings.ToUpper(buses[0]))
	if line, code, ok := r.gate(n.Part); !ok {
		b.WriteString(line)
		return b.String(), code, nil
	}
	if k.PeersOnly && visible < 2 {
		fmt.Fprintf(&b, "%s_SKIP: one device allocated; a peer link needs two, so there is nothing to soak\n", r.Marker)
		return b.String(), 2, nil
	}

	peer := map[string]bool{}
	for _, key := range k.PeerKeys {
		peer[key] = true
	}
	// A straggler needs peers to straggle behind. Its figures are the worst
	// device's, so the fold (Min for every figure a spread is taken of, which
	// a test holds to pkg/contract) reports them.
	straggling := n.Has(Straggler) && visible >= 2
	spreadOf := map[string]bool{}
	for _, s := range r.Spreads {
		if s.Of != "" && s.Unreported == "" {
			spreadOf[s.Of] = true
		}
	}
	eccHit := false
	eccKeys := map[string]bool{"ecc_errors": true, "ecc_corrected": true, "ecc_uncorrected": true}
	for _, key := range r.Fold {
		v := n.valueFor(kind, key)
		switch {
		case straggling && spreadOf[key]:
			v = n.stragglerValue(kind, key)
		case peer[key] && visible < 2:
			v = "n/a" // no peer path with one device
		case eccKeys[key] && !n.Part.ECC:
			v = "n/a" // no ECC subsystem NVML can see
		case key == "ecc_errors" && n.Has(ECCUncorrected):
			v, eccHit = "2", true
		case key == "ecc_uncorrected" && n.Has(ECCUncorrected):
			v = "2"
		case key == "ecc_corrected" && n.Has(ECCUncorrected):
			v = "0" // the 2 errors above are both uncorrected
		}
		kv(key, v)
	}
	for _, key := range r.Unmeasurable {
		kv(key, "n/a")
	}

	// device_fold.h's printFold bookkeeping.
	kv("device_count", visible)
	kv("devices_visible", visible)
	kv("device_window_s", 60)
	kv("device_concurrency", "all")
	kv("worst_device_index", visible-1)
	kv("worst_device_pci_bus_id", strings.ToUpper(buses[visible-1]))
	kv("device_homogeneous", "true")
	for _, s := range r.Spreads {
		if v, ok := n.spread(kind, s, visible, straggling); ok {
			kv(s.Key, v)
		}
	}

	// A runner that judges its own clock floor judges the worst device's
	// clock, and a straggler's is the throttled one.
	clockStraggles := straggling && spreadOf["sustained_clock_pct"]
	switch {
	case r.FailsOnThrottle && (n.Has(Throttle) || clockStraggles):
		fmt.Fprintf(&b, "%s_FAIL: the board throttled under load; sustained clock under the floor\n", r.Marker)
		return b.String(), 1, nil
	case r.FailsOnECC && eccHit:
		fmt.Fprintf(&b, "%s_FAIL: 2 ECC error(s) accumulated during the run\n", r.Marker)
		return b.String(), 1, nil
	}
	fmt.Fprintf(&b, "%s_PASS\n", r.Marker)
	return b.String(), 0, nil
}

// spread is what the runner prints for one peer spread on this node, and
// whether it prints it at all: device_fold.h's spreadOf over the visible
// devices' figures, every peer reading the healthy figure and a straggler its
// own. One device is n/a through printFold, and prints nothing from
// p2p_soak.h, which has no link to measure.
func (n *Node) spread(kind string, s Spread, visible int, straggling bool) (string, bool) {
	if s.Unreported != "" {
		return "", false
	}
	if visible < 2 {
		if s.Literal {
			return "", false
		}
		return "n/a", true
	}
	if s.Of == "" || !straggling {
		return "0.00", true // identical devices, identical windows
	}
	hi, err1 := strconv.ParseFloat(n.valueFor(kind, s.Of), 64)
	lo, err2 := strconv.ParseFloat(n.stragglerValue(kind, s.Of), 64)
	if err1 != nil || err2 != nil || hi <= 0 {
		return "", false // readings admit no ratio: omitted, never declared
	}
	if lo > hi {
		hi, lo = lo, hi
	}
	return fmt.Sprintf("%.2f", (hi-lo)/hi*100), true
}

// stragglerValue is a straggling device's figure for key: the throttled
// board's where the unit has one, half the healthy figure where it does not.
func (n *Node) stragglerValue(kind, key string) string {
	healthy := n.valueAt(kind, key, n.Has(Throttle))
	if v := n.valueAt(kind, key, true); v != healthy {
		return v
	}
	f, err := strconv.ParseFloat(healthy, 64)
	if err != nil {
		return healthy
	}
	return strconv.FormatFloat(f/2, 'f', -1, 64)
}

// valueFor picks a plausible value for one runner key from the UNIT the
// contract registers for its canonical name, so a key whose meaning changes in
// pkg/contract changes what is simulated for it.
func (n *Node) valueFor(kind, key string) string {
	return n.valueAt(kind, key, n.Has(Throttle))
}

// valueAt is valueFor on a device that is, or is not, throttled.
func (n *Node) valueAt(kind, key string, hot bool) string {
	name := CanonicalName(kind, key)
	m, _ := contract.Lookup(name)
	switch m.Unit {
	case contract.UnitPercent:
		if hot {
			return "52.25"
		}
		return "97.50"
	case contract.UnitCelsius:
		if hot {
			return "92.0"
		}
		return "74.0"
	case contract.UnitWatts:
		return "300.00"
	case contract.UnitTeraflops:
		return "100.000"
	case contract.UnitGigabytesPerSecond:
		return "1000.00"
	case contract.UnitMegahertz:
		if hot {
			return "1050"
		}
		return "1980"
	case contract.UnitMilliseconds:
		return "1500.0"
	}
	lower := strings.ToLower(name)
	switch {
	case strings.HasPrefix(lower, "max") && strings.Contains(lower, "error"):
		return "0.000122" // a numerical error bound, inside every runner's tolerance
	case strings.Contains(lower, "iterations") || strings.Contains(lower, "transitions"):
		return "400"
	case hot && strings.Contains(lower, "throttl"):
		return "37"
	}
	return "0" // a counter: miscompares, non-finite values, ECC, throttle events
}

// CanonicalName is the name pkg/runner gives a runner key for a kind.
func CanonicalName(kind, key string) string {
	for k := range runner.Parse(kind, key+"=1\n", 0).Metrics {
		return k
	}
	return ""
}
