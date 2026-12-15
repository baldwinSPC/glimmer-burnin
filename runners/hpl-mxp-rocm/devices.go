// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The accelerators this pod may use, and how they are watched.
//
// Everything here reads the filesystem, never a vendor library: the wrapper
// is CGO-free and standard-library-only, so the HIP runtime it would need to
// ask "how many devices" lives only in the benchmark binary. The answers come
// from what the runtime itself opens.

// renderNodes lists /dev/dri/renderD* — the device nodes HIP opens. A device
// plugin passes a pod exactly the render nodes it allocated, so this is the
// count the benchmark's hipGetDeviceCount will see. /sys/class/kfd's topology
// is NOT used for the count, because sysfs is not namespaced and lists every
// GPU on the host whatever the pod was given.
func renderNodes(devDir string) []string {
	matches, _ := filepath.Glob(filepath.Join(devDir, "renderD*"))
	sort.Strings(matches)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, filepath.Base(m))
	}
	return out
}

// budgetState is what BURNIN_RESOURCE_LIMITS and BURNIN_RESOURCE_CLAIMS
// established.
type budgetState int

const (
	budgetAbsent budgetState = iota
	budgetEstablished
	budgetMalformed
	// A DRA claim took every AMD GPU on the node: every render node the pod
	// sees is its own, so there is no count to compare (device_fold.h's
	// AllOfNode). Iterated like an absent budget.
	budgetAllOfNode
)

// parseBudget is the pod's AMD accelerator allocation: its limits
// (parseLimits) plus the AMD accelerators its DRA claims hold
// (parseResourceClaims, from the runnerlib stamp: gpu.amd.com and
// gpu.amd.com-spx are counted, another .amd.com class is refused, "all" is the
// whole node and "?" is unestablished). The same rule as device_fold.h's
// parseBudget for the amd.com/ domain. A broken limits budget is not rescued
// by a claim.
func parseBudget(limits string, limitsSet bool, claims string, claimsSet bool) (budgetState, int, string) {
	state, n, detail := parseLimits(limits, limitsSet)
	if state == budgetMalformed {
		return state, n, "BURNIN_RESOURCE_LIMITS: " + detail
	}
	cs, claimed, why := parseResourceClaims(claims, claimsSet, amdClaimClasses())
	switch cs {
	case claimsUnreadable:
		return budgetMalformed, 0, why
	case claimsAllOfNode:
		return budgetAllOfNode, 0, ""
	case claimsCounted:
		return budgetEstablished, n + claimed, ""
	}
	return state, n, detail
}

// parseLimits reads the AMD accelerator count out of BURNIN_RESOURCE_LIMITS
// (the pod's own limits, verbatim, "name=qty,name=qty"). It is the same rule
// as device_fold.h's parseLimits for the amd.com/ domain: only amd.com/gpu is
// ours, an amd.com/ name that is not is refused rather than guessed at, and
// limits that name no AMD resource at all mean the pod was allocated none.
func parseLimits(raw string, set bool) (budgetState, int, string) {
	if !set {
		return budgetAbsent, 0, ""
	}
	if raw == "" {
		return budgetMalformed, 0, "(set but empty)"
	}
	total, matched := 0, false
	for _, item := range strings.Split(raw, ",") {
		if item == "" {
			continue
		}
		name, qty, ok := strings.Cut(item, "=")
		if !ok {
			return budgetMalformed, 0, item
		}
		if !strings.HasPrefix(name, "amd.com/") {
			continue
		}
		if name != "amd.com/gpu" {
			return budgetMalformed, 0, name + " is an amd.com/ resource this runner does not know how to count"
		}
		n, err := strconv.Atoi(qty)
		if err != nil || n < 0 {
			return budgetMalformed, 0, item
		}
		total += n
		matched = true
	}
	if !matched {
		return budgetEstablished, 0, ""
	}
	return budgetEstablished, total, ""
}

// gfxTargets reads every GPU agent's gfx target from the KFD topology. A CPU
// node reports gfx_target_version 0 and is skipped. The topology is host-wide
// (see renderNodes), so this answers "which parts are in this box", which is
// what a build-target check needs: an image with no kernel for a part in the
// box must refuse before launching, not crash inside rocBLAS.
func gfxTargets(topologyDir string) []string {
	props, _ := filepath.Glob(filepath.Join(topologyDir, "*", "properties"))
	seen := map[string]bool{}
	var out []string
	for _, p := range props {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.Fields(line)
			if len(f) != 2 || f[0] != "gfx_target_version" {
				continue
			}
			v, err := strconv.Atoi(f[1])
			if err != nil || v == 0 {
				continue
			}
			t := gfxName(v)
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

// gfxName converts KFD's decimal gfx_target_version (major*10000 +
// minor*100 + stepping) to the LLVM target name: 90402 is gfx942, 90010 is
// gfx90a — minor and stepping are single HEX digits in the name, which is why
// gfx90a is not "gfx9010".
func gfxName(v int) string {
	major, minor, step := v/10000, (v/100)%100, v%100
	return fmt.Sprintf("gfx%d%x%x", major, minor, step)
}

// unsupported returns the targets present that the image carries no code for.
func unsupported(present []string, built string) []string {
	have := map[string]bool{}
	for _, t := range strings.Fields(built) {
		have[t] = true
	}
	var out []string
	for _, t := range present {
		if !have[t] {
			out = append(out, t)
		}
	}
	return out
}

// judgedTargets are the Instinct parts this runner was written and reviewed
// for: rocHPL-MxP's own CDNA list, less the parts thermal-soak-rocm's ceiling
// table has no row for. The image builds every entry of the shared rocm_targets
// list, RDNA included, but building code for a part is not the same as having
// run the solve on it. A part outside this set (gfx1100, the Strix Halo
// APU's gfx1151, or a site build for a newer Instinct such as gfx1250) is
// refused as unjudged rather than measured by an unverified port. An explicit
// list rather than a gfx9 prefix, because CDNA 5 (gfx1250) is a gfx12 name.
const judgedTargets = "gfx90a gfx942 gfx950"

// unjudged returns the targets present that are not in judgedTargets.
func unjudged(present []string) []string {
	return unsupported(present, judgedTargets)
}

// vramBytes is the SMALLEST total VRAM across this pod's render nodes, read
// from amdgpu's mem_info_vram_total. The smallest, because the benchmark's
// local matrix is the same size on every rank and must fit on the smallest.
// Zero means it could not be read, and the caller then needs an explicit N.
func vramBytes(sysDRM string, nodes []string) uint64 {
	var min uint64
	for _, n := range nodes {
		raw, err := os.ReadFile(filepath.Join(sysDRM, n, "device", "mem_info_vram_total"))
		if err != nil {
			return 0
		}
		v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || v == 0 {
			return 0
		}
		if min == 0 || v < min {
			min = v
		}
	}
	return min
}

// ── power and temperature over the window ───────────────────────────────────

// hwmonOf finds a render node's hwmon directory. amdgpu exposes exactly one per
// device; the first in sorted order is taken, as thermal-soak-rocm does.
func hwmonOf(sysDRM, node string) string {
	hw, _ := filepath.Glob(filepath.Join(sysDRM, node, "device", "hwmon", "hwmon*"))
	if len(hw) == 0 {
		return ""
	}
	sort.Strings(hw)
	return hw[0]
}

func readMicro(path string) (float64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// deviceWatch is one accelerator's readings over the window.
type deviceWatch struct {
	hwmon      string
	peakPowerW float64
	havePower  bool
	peakTempC  float64
	sumTempC   float64
	tempN      int
}

// sample reads one power and one temperature value. power1_average is
// preferred and power1_input is the fallback, in that order, as in
// thermal-soak-rocm (amdgpu exposes one or the other depending on the part);
// temp1_input is the edge sensor, the same one that runner reports.
func (d *deviceWatch) sample() {
	if d.hwmon == "" {
		return
	}
	if v, ok := readMicro(filepath.Join(d.hwmon, "power1_average")); ok {
		d.notePower(v / 1e6)
	} else if v, ok := readMicro(filepath.Join(d.hwmon, "power1_input")); ok {
		d.notePower(v / 1e6)
	}
	if v, ok := readMicro(filepath.Join(d.hwmon, "temp1_input")); ok {
		c := v / 1000
		if d.tempN == 0 || c > d.peakTempC {
			d.peakTempC = c
		}
		d.sumTempC += c
		d.tempN++
	}
}

func (d *deviceWatch) notePower(w float64) {
	if !d.havePower || w > d.peakPowerW {
		d.peakPowerW = w
	}
	d.havePower = true
}

// watcher samples every device of this pod on a period until stopped.
type watcher struct {
	mu      sync.Mutex
	devices []*deviceWatch
	stop    chan struct{}
	done    chan struct{}
}

func startWatcher(sysDRM string, nodes []string, period time.Duration) *watcher {
	w := &watcher{stop: make(chan struct{}), done: make(chan struct{})}
	for _, n := range nodes {
		w.devices = append(w.devices, &deviceWatch{hwmon: hwmonOf(sysDRM, n)})
	}
	go func() {
		defer close(w.done)
		t := time.NewTicker(period)
		defer t.Stop()
		for {
			w.mu.Lock()
			for _, d := range w.devices {
				d.sample()
			}
			w.mu.Unlock()
			select {
			case <-w.stop:
				return
			case <-t.C:
			}
		}
	}()
	return w
}

// finish stops sampling and prints this node's power and thermal metrics.
//
// Each is the WORST device on the node, which is the registry's direction for
// all three (Max), and each is OMITTED where no device produced a reading — a
// node whose hwmon was unreadable reports nothing rather than a zero, so a
// gate on it fails that node instead of certifying it. Across the ranks of a
// group the same names combine Max, and the stored readings name the rank
// that gave each value: that is the per-tray dissent a rack-level run is for.
func (w *watcher) finish() {
	close(w.stop)
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	var peakP, peakT, meanT float64
	var haveP, haveT bool
	for _, d := range w.devices {
		if d.havePower && (!haveP || d.peakPowerW > peakP) {
			peakP, haveP = d.peakPowerW, true
		}
		if d.tempN > 0 {
			if !haveT || d.peakTempC > peakT {
				peakT = d.peakTempC
			}
			if m := d.sumTempC / float64(d.tempN); !haveT || m > meanT {
				meanT = m
			}
			haveT = true
		}
	}
	if haveP {
		metric("powerDrawW", strconv.FormatFloat(peakP, 'f', 1, 64))
	}
	if haveT {
		metric("gpuTempC", strconv.FormatFloat(peakT, 'f', 1, 64))
		metric("meanTempUnderLoadC", strconv.FormatFloat(meanT, 'f', 1, 64))
	}
	if !haveP && !haveT {
		logf("no hwmon power or temperature reading on any device; the thermal metrics are omitted, not zero")
	}
}
