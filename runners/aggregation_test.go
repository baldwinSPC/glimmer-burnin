// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// canonicalFor runs one raw key through the real parser for the runner's kind,
// so an alias-table entry is honoured exactly as it is at harvest time.
func canonicalFor(t *testing.T, dir, raw string) string {
	t.Helper()
	kind, _ := kindForDir(dir)
	parsed := runner.Parse(string(kind), raw+"=1\n", 0)
	for k := range parsed.Metrics {
		return k
	}
	t.Fatalf("%s: raw key %q did not parse to a metric name", dir, raw)
	return ""
}

// TestRunnerEmittedCountersAggregateByTheirWindow is the registry test #752
// asked for: a counter a runner DIFFERENCES over its own window must be
// Sum-aggregated, and a total it reads since reset must not be.
//
// The registry cannot see the difference on its own — "count of ECC errors" is
// both — and the wrong answer is silent in both directions: Last over a delta
// shows a segmented soak only its final window, so an error at hour two never
// reaches the gate; Sum over a lifetime total multiplies the part's history by
// the number of windows. So each row names the SOURCE LINE that makes the key a
// delta or a lifetime total, and the test fails if that line moves, which is the
// moment somebody should look at the aggregation again.
func TestRunnerEmittedCountersAggregateByTheirWindow(t *testing.T) {
	type row struct {
		dir, file, raw, evidence string
	}
	const soakECCDelta = `r.values["ecc_errors"] = static_cast<double>(dc + du);`
	const soakECCCorrected = `r.values["ecc_corrected"] = static_cast<double>(dc);`
	const soakECCUncorrected = `r.values["ecc_uncorrected"] = static_cast<double>(du);`
	deltas := []row{
		// The soak family: volatile corrected + uncorrected, read at window
		// start and again at the end (#628).
		{"gpu-burn", "soak_core.cuh", "ecc_errors", soakECCDelta},
		{"thermal-soak", "soak_core.cuh", "ecc_errors", soakECCDelta},
		{"power-swing", "soak_core.cuh", "ecc_errors", soakECCDelta},
		{"gpu-burn", "soak_core.cuh", "ecc_corrected", soakECCCorrected},
		{"gpu-burn", "soak_core.cuh", "ecc_uncorrected", soakECCUncorrected},
		{"thermal-soak", "soak_core.cuh", "ecc_corrected", soakECCCorrected},
		{"thermal-soak", "soak_core.cuh", "ecc_uncorrected", soakECCUncorrected},
		{"power-swing", "soak_core.cuh", "ecc_corrected", soakECCCorrected},
		{"power-swing", "soak_core.cuh", "ecc_uncorrected", soakECCUncorrected},
		// Xids counted from /dev/kmsg over the test's own load window.
		{"gpu-burn", "soak_core.cuh", "xid_count", `std::printf("xid_count=%ld\n", m.xidCount);`},
		{"thermal-soak", "soak_core.cuh", "xid_count", `std::printf("xid_count=%ld\n", m.xidCount);`},
		{"power-swing", "soak_core.cuh", "xid_count", `std::printf("xid_count=%ld\n", m.xidCount);`},
		{"gpu-burn-rocm", "soak_core_rocm.h", "xid_count", `std::printf("xid_count=%ld\n", m.xidCount);`},
		{"thermal-soak-rocm", "soak_core_rocm.h", "xid_count", `std::printf("xid_count=%ld\n", m.xidCount);`},
		// pcie-link-soak: the kernel log and both ends' AER counters over its
		// own window (#942); pcie_link.h's Counter keeps the delta.
		{"pcie-link-soak", "pcie_link_soak.cu", "xid_count", `std::printf("xid_count=%ld\n", tally.xidCount);`},
		{"pcie-link-soak-rocm", "pcie_link_soak_rocm.cc", "xid_count", `std::printf("xid_count=%ld\n", tally.xidCount);`},
		{"pcie-link-soak", "pcie_link_soak.cu", "pcie_aer_correctable", `rep.values["pcie_aer_correctable"] = n;`},
		{"pcie-link-soak", "pcie_link_soak.cu", "pcie_aer_uncorrectable", `rep.values["pcie_aer_uncorrectable"] = static_cast<double>(r.aerDev.uncorrectable() + r.aerPort.uncorrectable());`},
		{"pcie-link-soak", "pcie_link_soak.cu", "pcie_link_downgrades", `rep.values["pcie_link_downgrades"] = static_cast<double>(r.link.downgrades);`},
		{"pcie-link-soak", "pcie_link_soak.cu", "pcie_copy_miscompares", `rep.values["pcie_copy_miscompares"] = static_cast<double>(r.copyMiscompares);`},
		// cpu-bench: throttle counters read before and after the run, and
		// machine checks counted from /dev/kmsg over the same run (#951).
		{"cpu-bench", "cpu_bench.cc", "cpuThrottleEventsDelta", `std::printf("cpuThrottleEventsDelta=%llu\n", coreEv + pkgEv);`},
		{"cpu-bench", "cpu_bench.cc", "cpuCoreThrottleEventsDelta", `std::printf("cpuCoreThrottleEventsDelta=%llu\n", coreEv);`},
		{"cpu-bench", "cpu_bench.cc", "cpuPackageThrottleEventsDelta", `std::printf("cpuPackageThrottleEventsDelta=%llu\n", pkgEv);`},
		{"cpu-bench", "cpu_bench.cc", "cpuMceCorrected", `std::printf("cpuMceCorrected=%ld\n", mce.corrected);`},
		{"cpu-bench", "cpu_bench.cc", "cpuMceUncorrected", `std::printf("cpuMceUncorrected=%ld\n", mce.uncorrected);`},
		{"cpu-bench", "cpu_bench.cc", "cpuMceUnattributed", `std::printf("cpuMceUnattributed=%ld\n", mce.unattributed);`},
		// host-health's windowed event counters.
		{"host-health", "kernlog.go", "xid_count", `kmwEmitTally(out.set, &k.win.t)`},
		{"host-health", "sysfs.go", "pcie_replay_count", `out.setInt(keyPCIeReplayCount, d)`},
		{"host-health", "sysfs.go", "nic_link_down", `out.setInt(keyNICLinkDown, d)`},
		{"host-health", "kernlog.go", "amdgpu_page_fault_count", `out.setInt(keyAMDGPUPageFaultCount, k.win.t.AMDClasses[amdgpuPageFaultClass])`},
		{"host-health", "amdwindow.go", "amdgpu_fence_ring_resets", `out.setInt(keyAMDGPUFenceRingResets, int64(len(reset)))`},
		// The shared fabric counter reader (#948): DiffFabric's per-counter
		// delta over the measurement, summed by Summarize.
		{"ib-write-bw", "zz_fabriccounters.go", "fabricErrorDelta", `pd.Moved[n] = av - bv`},
		{"fabric-soak", "zz_fabriccounters.go", "serverFabricErrorDelta", `name = "serverFabricErrorDelta"`},
		{"nccl", "zz_fabriccounters.go", "fabricFecUncorrectableBlocksDelta", `s.FecUncorrectable += v`},
		{"nccl-rocm", "fabric_counters.h", "fabricErrorDelta", `const unsigned long long v = av->second - c.second;`},
	}
	lifetimes := []row{
		// host-health's damage counters are the part's history (#628).
		{"host-health", "nvidia.go", "ecc_errors", `out.setCounter(keyECCErrors, uncAgg, asDeclaration(eccState, eccHW))`},
		{"host-health", "amd.go", "ecc_errors", `out.setCounter(keyECCErrors, after.uncorrected, state)`},
		{"host-health", "nvidia.go", "rows_remapped", `out.setCounter(keyRowsRemapped, corr+unc,`},
	}

	check := func(r row, want func(contract.Aggregation) bool, what string) {
		raw, err := os.ReadFile(filepath.Join(r.dir, r.file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), r.evidence) {
			t.Errorf("%s/%s no longer contains %q, the line that makes %s %s; re-read it and fix this row AND the registry together",
				r.dir, r.file, r.evidence, r.raw, what)
			return
		}
		name := canonicalFor(t, r.dir, r.raw)
		m, ok := contract.Lookup(name)
		if !ok {
			t.Errorf("%s's %s (%s) is %s but not registered, so a segmented soak would fold it Last", r.dir, r.raw, name, what)
			return
		}
		if !want(m.Aggregation) {
			t.Errorf("%s's %s (%s) is %s but aggregates %s across windows", r.dir, r.raw, name, what, m.Aggregation)
		}
	}
	for _, r := range deltas {
		check(r, func(a contract.Aggregation) bool { return a == contract.AggSum }, "a per-window delta")
	}
	for _, r := range lifetimes {
		check(r, func(a contract.Aggregation) bool { return a == contract.AggLast }, "a lifetime total")
	}

	// One name, one meaning: the same canonical name may not be a delta for one
	// runner and a lifetime total for another, which is the whole of #628.
	deltaNames := map[string]string{}
	for _, r := range deltas {
		deltaNames[canonicalFor(t, r.dir, r.raw)] = r.dir
	}
	for _, r := range lifetimes {
		name := canonicalFor(t, r.dir, r.raw)
		if other, clash := deltaNames[name]; clash {
			t.Errorf("%s is a lifetime total from %s and a per-window delta from %s; two measurands need two names", name, r.dir, other)
		}
	}
}

// TestDeviceAttributionSubjectMatchesEachRunnersFold holds
// contract.AttributionSubject to the runners. worstDeviceIndex names the
// device behind the primaryKey a runner passes to devices::fold, and the soak
// fold carries it with that metric's aggregate — so a runner whose primary key
// is not its kind's subject would have its attribution follow a figure it does
// not explain.
//
// The primary is either the literal third argument of devices::fold, or — for
// the shared soak engines, which pass foldRules.front().key — the FIRST entry
// of the kind's own kDeviceFold table.
func TestDeviceAttributionSubjectMatchesEachRunnersFold(t *testing.T) {
	explicit := regexp.MustCompile(`devices::fold\(\s*\w+,\s*kDeviceFold,\s*"([a-z0-9_]+)"\)`)
	tableStart := regexp.MustCompile(`kDeviceFold(?:\[\])?\s*=\s*\{`)
	entry := regexp.MustCompile(`\{"([a-z0-9_]+)",\s*(?:burnin::)?(?:devices::)?Fold::(?:Min|Max|Sum|Once)\}`)

	checked := 0
	for _, d := range runnerDirs(t) {
		if !sourceMentions(t, d, `#include "device_fold.h"`) {
			continue
		}
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		var primary, first string
		frontKey := false
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasSuffix(name, "_test.cc") || name == "device_fold.h" {
				continue
			}
			switch filepath.Ext(name) {
			case ".cu", ".cuh", ".cc", ".h":
			default:
				continue
			}
			raw, err := os.ReadFile(filepath.Join(d, name))
			if err != nil {
				t.Fatal(err)
			}
			body := string(raw)
			if m := explicit.FindStringSubmatch(body); m != nil {
				primary = m[1]
			}
			if strings.Contains(body, "foldRules.front().key") {
				frontKey = true
			}
			if loc := tableStart.FindStringIndex(body); loc != nil {
				if m := entry.FindStringSubmatch(body[loc[1]:]); m != nil {
					first = m[1]
				}
			}
		}
		if primary == "" && frontKey {
			primary = first
		}
		if primary == "" {
			continue // memory-bw: the budget check only, no fold (see devicefold_test.go)
		}
		kind, _ := kindForDir(d)
		got := canonicalFor(t, d, primary)
		want, ok := contract.AttributionSubject(kind)
		if !ok {
			t.Errorf("%s folds devices on %s (%s) but contract.AttributionSubject(%q) has no entry, so a segmented soak cannot keep worstDeviceIndex with the figure it explains",
				d, primary, got, kind)
			continue
		}
		if got != want {
			t.Errorf("%s names worstDeviceIndex from %s (%s), but contract.AttributionSubject(%q) = %s; the soak fold would carry the index with a figure it does not explain",
				d, primary, got, kind, want)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("found no runner fold to check; the patterns this guard reads have moved")
	}
	t.Logf("checked %d runners' attribution subjects", checked)
}
