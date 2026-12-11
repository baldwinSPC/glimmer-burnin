package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The RVS modules this runner can drive. Each is one that ROCm Validation
// Suite documents a JSON result schema for (docs/schemas/<module>.schema at the
// pinned commit); a module with no documented machine-readable result — rcqt,
// and the deprecated gm, pesm, smqt — is not offered, because a wrapper that
// cannot read a module's answer can only guess it.
const (
	modGPUP  = "gpup"
	modPEQT  = "peqt"
	modMem   = "mem"
	modBabel = "babel"
	modPEBB  = "pebb"
	modPBQT  = "pbqt"
	modGST   = "gst"
	modIET   = "iet"
	modTST   = "tst"
)

// moduleOrder is the order modules run in and the order they are reported in.
// gpup is first on purpose: it is the device roster every later module is held
// against.
var moduleOrder = []string{
	modGPUP, modPEQT, modMem, modBabel, modPEBB, modPBQT, modGST, modIET, modTST,
}

// class says what a module's "pass" can be trusted to mean. This is the most
// important table in the runner, and it comes from reading the module sources,
// not the documentation: three of the modules print "pass": "true"
// unconditionally.
type class int

const (
	// classRoster: gpup enumerates device properties. It asserts nothing about
	// health; its job is to say which devices RVS can see.
	classRoster class = iota
	// classVerdict: the module computes pass from a comparison it made — mem
	// (errors == 0), peqt (every capability matched), gst/iet/tst (target met
	// within tolerance). "pass": "false" is a hardware verdict.
	classVerdict
	// classMeasure: babel, pebb and pbqt emit "pass": "true" as a constant
	// next to every record (babel rvs_stress.cpp, pebb action.cpp, pbqt
	// action.cpp). The key carries no information. These modules MEASURE; what
	// counts as a good number is the profile's decision, so the runner reports
	// that the measurement was taken and never fails on it.
	classMeasure
)

type moduleSpec struct {
	class class
	// perDevice: one record per device is expected, so a device missing from
	// the roster's list is a coverage gap rather than a skipped nicety.
	perDevice bool
	// nominal is how long the module is expected to take. UNMEASURED: no one
	// has run this on a part yet, so these are upper-bound guesses used to
	// derive a level from a duration and to size the runner's own timeout —
	// never to excuse a short run.
	nominal time.Duration
	// stress modules need a target the runner cannot know (see README).
	stress bool
	// readKeys are the result-document keys the reader depends on for this
	// module. The image build checks each against RVS's own schema at the
	// pinned commit (--print-modules), so a rename upstream fails the build
	// instead of reading as "no measurement" on a fleet.
	readKeys []string
}

var moduleSpecs = map[string]moduleSpec{
	modGPUP:  {class: classRoster, perDevice: true, nominal: 30 * time.Second, readKeys: []string{"gpu_id", "properties"}},
	modPEQT:  {class: classVerdict, perDevice: true, nominal: 30 * time.Second, readKeys: []string{"gpu_id", "pass"}},
	modMem:   {class: classVerdict, perDevice: true, nominal: 20 * time.Minute, readKeys: []string{"gpu_id", "errors", "pass"}},
	modBabel: {class: classMeasure, perDevice: true, nominal: 5 * time.Minute, readKeys: []string{"gpu_id", "MBytes/sec"}},
	modPEBB:  {class: classMeasure, nominal: 5 * time.Minute, readKeys: []string{"throughput"}},
	modPBQT:  {class: classMeasure, nominal: 5 * time.Minute, readKeys: []string{"throughput"}},
	modGST:   {class: classVerdict, perDevice: true, stress: true, readKeys: []string{"gpu_id", "pass"}},
	modIET:   {class: classVerdict, perDevice: true, stress: true, readKeys: []string{"gpu_id", "pass"}},
	modTST:   {class: classVerdict, perDevice: true, stress: true, readKeys: []string{"gpu_id", "pass"}},
}

// levelModules maps this runner's levels onto RVS modules. They are THIS
// project's levels, not RVS's: RVS's own `-r 1..5` selects per-platform config
// files under conf/<platform>/levels/, and the platform comes from a PCI
// device-id table that has no entry for the RDNA3.5 APU this was written
// around (gfx1151) — `rvs -r` has nothing to run there. So the levels are
// spelled out here, from modules that need no per-SKU target.
//
// pbqt (peer-to-peer) is not in a level: on a single-device node it has no
// peers and produces no records, which would turn every single-GPU level-3 run
// into an Error. gst, iet and tst are not either: each needs a target figure
// that is a fact about the part, which only the site can supply.
var levelModules = [4][]string{
	1: {modGPUP, modPEQT},
	2: {modGPUP, modPEQT, modMem, modBabel},
	3: {modGPUP, modPEQT, modMem, modBabel, modPEBB},
}

// namedLevels are spellings that match dcgm-diag's, so a profile that reads
// one reads the other.
var namedLevels = map[string]int{
	"short":  1,
	"quick":  1,
	"medium": 2,
	"long":   3,
}

const maxLevel = 3

type plan struct {
	level   int    // 0 when modules were named instead
	source  string // explicit | derived | modules
	modules []string
}

func (p plan) has(m string) bool {
	for _, x := range p.modules {
		if x == m {
			return true
		}
	}
	return false
}

// levelBudget is the sum of the nominal times of a level's modules.
func levelBudget(level int) time.Duration {
	if level < 1 || level > maxLevel {
		level = 1
	}
	var d time.Duration
	for _, m := range levelModules[level] {
		d += moduleSpecs[m].nominal
	}
	return d
}

// planBudget is the nominal time of a plan, with each stress module costing the
// stress duration plus a minute of RVS's own setup.
func planBudget(p plan, stress time.Duration) time.Duration {
	var d time.Duration
	for _, m := range p.modules {
		s := moduleSpecs[m]
		if s.stress {
			d += stress + time.Minute
		} else {
			d += s.nominal
		}
	}
	return d
}

// resolvePlan decides what to run.
//
// Level and modules are mutually exclusive: a level is a bundle, and naming
// modules as well would leave "which one did you mean?" for the runner to
// guess. An explicit level is never downgraded to fit the duration, for the
// reason dcgm-diag's is not: a quietly weaker test certifies a node against
// something it never ran. The runner bounds itself at the duration instead, so
// a level that does not fit ends as a legible Error.
func resolvePlan(levelRaw, modulesRaw string, duration time.Duration) (plan, error) {
	levelRaw = strings.ToLower(strings.TrimSpace(levelRaw))
	modulesRaw = strings.TrimSpace(modulesRaw)
	if levelRaw != "" && modulesRaw != "" {
		return plan{}, fmt.Errorf(
			"BURNIN_RVS_LEVEL and BURNIN_RVS_MODULES are both set; they are mutually exclusive " +
				"(a level is a bundle of modules), so say which one the profile means")
	}
	if modulesRaw != "" {
		mods, err := parseModules(modulesRaw)
		if err != nil {
			return plan{}, err
		}
		return plan{source: "modules", modules: mods}, nil
	}
	if levelRaw != "" {
		lvl, ok := namedLevels[levelRaw]
		if !ok {
			n, err := strconv.Atoi(levelRaw)
			if err != nil || n < 1 || n > maxLevel {
				return plan{}, fmt.Errorf(
					"BURNIN_RVS_LEVEL=%q is not a level: use 1-%d, or short/medium/long "+
						"(for gst, iet and tst name them in BURNIN_RVS_MODULES)", levelRaw, maxLevel)
			}
			lvl = n
		}
		return plan{level: lvl, source: "explicit", modules: levelModules[lvl]}, nil
	}
	lvl := 1
	for l := maxLevel; l >= 2; l-- {
		if duration >= levelBudget(l) {
			lvl = l
			break
		}
	}
	return plan{level: lvl, source: "derived", modules: levelModules[lvl]}, nil
}

// parseModules validates a comma-separated module list. gpup is always added:
// every other module's per-device results are checked against the devices it
// lists, so a run without it could not notice a device that went silent.
func parseModules(raw string) ([]string, error) {
	want := map[string]bool{modGPUP: true}
	for _, f := range strings.Split(raw, ",") {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if _, ok := moduleSpecs[f]; !ok {
			known := append([]string(nil), moduleOrder...)
			sort.Strings(known)
			return nil, fmt.Errorf("BURNIN_RVS_MODULES names %q, which is not a module this runner "+
				"reads (known: %s); rcqt, gm, pesm and smqt have no documented JSON result",
				f, strings.Join(known, ", "))
		}
		want[f] = true
	}
	if len(want) == 1 {
		return nil, fmt.Errorf("BURNIN_RVS_MODULES is set but names no module")
	}
	var mods []string
	for _, m := range moduleOrder {
		if want[m] {
			mods = append(mods, m)
		}
	}
	return mods, nil
}
