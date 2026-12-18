// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// A Node verdict describes EVERY accelerator on the node, gated on the worst;
// a single-device measurement on a multi-device node is a bug
// (docs/dev/multi-device.md). These guards are what keep that true in code
// rather than in a design note.

// deviceFoldHeader is the shared, CUDA-free header: one copy in
// runners/common, which every runner that carries it COPYs --from=common.
const deviceFoldHeader = "common/device_fold.h"

// TestEveryAcceleratorRunnerIteratesDevicesOrSaysWhyNot is the TOTAL table.
//
// Every runner directory that touches an accelerator is in exactly one of
// three states, and a new one that is in none fails the build:
//
//   - CONVERTED: its source uses the shared iteration helper, so it measures
//     every device it was allocated and folds them.
//   - EXEMPT, with the reason: the iteration happens somewhere this header
//     cannot reach (nvbandwidth iterates; dcgmi enumerates; NVML is already
//     per GPU), or the kind's measurement is one endpoint per pod by design.
//   - PENDING, with the issue that converts it: today's honest state for
//     every CUDA/HIP kernel in the tree. A PENDING runner that starts using
//     the helper fails until it is moved to CONVERTED — a table that is
//     allowed to be stale is a table nobody reads.
//
// The runners that touch no accelerator at all are exempt by construction
// (they are the noAccelerator set in TestDriverInjectionIsDeclaredWhereItIsNeeded)
// and are listed here too so the table is total over runnerDirs.
func TestEveryAcceleratorRunnerIteratesDevicesOrSaysWhyNot(t *testing.T) {
	// The claim is the INCLUDE, not a call spelling: a runner that converts with
	// `using namespace burnin::devices;` calls planIteration unqualified, and a
	// substring on the qualified name would read it as still pending. The
	// header is only ever included by a runner that iterates through it.
	const helper = `#include "device_fold.h"`

	converted := map[string]bool{
		"gpu-burn":            true,
		"thermal-soak":        true,
		"power-swing":         true,
		"gpu-burn-rocm":       true,
		"thermal-soak-rocm":   true,
		"clockprobe":          true,
		"clockprobe-rocm":     true,
		"compute-smoke":       true,
		"compute-smoke-rocm":  true,
		"compute-smoke-sm10x": true,
		"gemm-sweep":          true,
		"gemm-sweep-sm10x":    true,
		"power-swing-rocm":    true,
		// hpl-mxp's solver binary reads its allocation through the header
		// (probe) and folds every device's power and temperature through it
		// (watch); the solve itself is one MPI rank per allocated device.
		"hpl-mxp":         true,
		"gemm-sweep-rocm": true,
		// memory-bw's conversion is the allocation budget check around
		// nvbandwidth (#431) — see noFoldTable below for why it carries no
		// kDeviceFold table despite being CONVERTED. memory-bw-rocm's HIP loop
		// got the full per-device conversion, mirroring clockprobe-rocm.
		"memory-bw":      true,
		"memory-bw-rocm": true,
		// nccl (NVIDIA), as nccl-rocm below (#406): Node scope's
		// --local-multi-gpu drives every device it was allocated, through
		// parseBudget/planIteration, and budget != visible is exit 3; the Go wrapper applies the same rule
		// first (runners/nccl/nodebudget.go). Pair and Group scope still drive
		// every visible device, held to the driver's count by --local-devices.
		"nccl": true,
		// nccl-rocm's conversion is the allocation budget check (#670): every
		// rank drives every device it was allocated, one communicator each,
		// and budget != visible is exit 3. Like memory-bw it folds nothing —
		// the collective spans the devices itself — see noFoldTable below.
		"nccl-rocm":           true,
		"vram-pattern":        true,
		"vram-pattern-rocm":   true,
		"pcie-link-soak":      true,
		"pcie-link-soak-rocm": true,
		"gpudirect-storage":   true,
		// #941: one verdict over every directed link among every allocated
		// device; the fold names an end of the slowest link.
		"p2p-link-soak":      true,
		"p2p-link-soak-rocm": true,
	}

	exempt := map[string]string{
		"dcgm-diag":         "a node-wide, read-only diagnostic: dcgmi enumerates and diagnoses every device the driver exposes, loads nothing, and reports devices_visible rather than claiming deviceCount",
		"rvs-diag":          "rvs runs `device: all` and enumerates every device itself; the wrapper holds each module's per-device results against gpup's roster and fails closed on a device that went silent, and reports devices_visible rather than claiming deviceCount",
		"host-health":       "a node-wide, read-only probe: NVML per GPU already, loads nothing, reports devices_visible rather than claiming deviceCount",
		"fingerprint-probe": "READS ABOUT accelerators over sysfs and never opens one",
		"hpl-mxp-rocm":      "the collective over every allocated accelerator IS the measurement: one MPI rank per render node the pod was given, budget read from BURNIN_RESOURCE_LIMITS and refused (exit 3) when it differs from what is visible, and a node short of BURNIN_EXPECTED_ACCELERATORS failed (exit 1) through the shared Go acceleratorShortfall; the solve is one number for the whole grid, and the per-node power and temperature are already the worst device",
		"gpudirect-rdma":    "a Pair kind: one endpoint per pod IS the measurement",
		"ib-write-bw":       "no accelerator; RDMA verbs over the wire",
		"fabric-soak":       "no accelerator; iterates ib_write_bw over the wire",
		"memory-stress":     "no accelerator; host RAM",
		"memory-retention":  "no accelerator; host RAM held untouched, not iterated",
		"disk-io":           "no accelerator; storage",
		"cpu-bench":         "no accelerator; host CPU and host memory",
		"cpu-soak":          "no accelerator; host CPU",
		"disk-soak":         "no accelerator; storage",
		"tcp-baseline":      "no accelerator; the kernel TCP stack",
		"fabric-bw":         "no accelerator; libfabric over the wire",
		"redfish-oob":       "no accelerator; reads a BMC over the network",
		"node-cycle":        "no accelerator; cycles the node or a link, and the inventory comparison is the fingerprint probe's",
	}

	// PENDING: every CUDA/HIP kernel that today takes device 0. Each names the
	// delivery step in docs/dev/multi-device.md that converts it; the issue
	// number is the issue that converts it.
	pending := map[string]string{
		// xpu-diag is UNVERIFIED (#172): it targets one device_id per
		// `xpu-smi diag` invocation (unlike dcgmi, which enumerates every
		// device itself), so a real Node-scope conversion means discovering
		// every device via `xpu-smi discovery -j` and looping — deferred
		// because nobody has run this against real hardware to verify the
		// discovery JSON shape against. Go wrappers cannot use device_fold.h
		// (a C++ header) regardless; the eventual fix is a Go-side loop, not
		// an #include.
		"xpu-diag": "#474 — single device_id per xpu-smi diag invocation; needs a discovery+loop conversion once real hardware exists to verify the discovery JSON against",
	}

	for _, d := range runnerDirs(t) {
		uses := sourceMentions(t, d, helper)
		switch {
		case converted[d]:
			if !uses {
				t.Errorf("%s is listed as CONVERTED but its source never calls %s; it is back to measuring one device and nothing says so", d, helper)
			}
		case exempt[d] != "":
			if uses {
				t.Errorf("%s is EXEMPT (%s) but its source calls %s; either the exemption is stale or the helper is being used where the design says it does not apply", d, exempt[d], helper)
			}
		case pending[d] != "":
			if uses {
				t.Errorf("%s is listed as PENDING (%s) but already calls %s; move it to CONVERTED so the table stays true", d, pending[d], helper)
			}
		default:
			t.Errorf("runners/%s is in none of CONVERTED, EXEMPT or PENDING in TestEveryAcceleratorRunnerIteratesDevicesOrSaysWhyNot. "+
				"An accelerator runner that measures one device on a multi-device node certifies hardware nobody measured; "+
				"either use the shared iteration helper (device_fold.h), or say why this runner does not need to", d)
		}
	}

	// A CONVERTED runner must also carry the header — the helper is header-only.
	for d := range converted {
		if err := statRunnerFile(t, d, "device_fold.h"); err != nil {
			t.Errorf("%s is CONVERTED but carries no device_fold.h: %v", d, err)
		}
	}
}

// TestEveryConvertedRunnerFailsWhenAnExpectedAcceleratorIsMissing keeps "no
// accelerator visible" from being a Skip on a node the operator knows carries
// accelerators. The decision is in planIteration; the part a runner can get
// wrong is not passing it the expectation, or not turning its Fail outcome into
// exit 1 (an unhandled outcome would fall through to "iterate").
func TestEveryConvertedRunnerFailsWhenAnExpectedAcceleratorIsMissing(t *testing.T) {
	header, err := os.ReadFile(deviceFoldHeader)
	if err != nil {
		t.Fatal(err)
	}
	if want := `kExpectedEnv = "` + contract.EnvExpectedAccelerators + `"`; !strings.Contains(string(header), want) {
		t.Errorf("device_fold.h does not read %s (want %s): the operator would set a variable no runner reads",
			contract.EnvExpectedAccelerators, want)
	}
	if !strings.Contains(string(header), `kExpectedHardwareAbsent = "ExpectedHardwareAbsent"`) {
		t.Errorf("device_fold.h no longer names its Fail ExpectedHardwareAbsent, the word the operator uses for the same fault on the fabric kinds")
	}

	checked := 0
	for _, d := range runnerDirs(t) {
		if !sourceMentions(t, d, `#include "device_fold.h"`) {
			continue
		}
		checked++
		if !sourceMentions(t, d, "devices::parseExpected(std::getenv(devices::kExpectedEnv))") {
			t.Errorf("%s plans its iteration without the operator's %s, so a node that lost its accelerators is a Skip there",
				d, contract.EnvExpectedAccelerators)
		}
		if !sourceMentions(t, d, "devices::Plan::Fail") {
			t.Errorf("%s never handles devices::Plan::Fail, so an expected-but-missing accelerator would fall through to iteration", d)
		}
	}
	if checked == 0 {
		t.Fatal("found no runner that includes device_fold.h, which cannot be right")
	}
}

// sourceMentions reports whether any SOURCE file (never a README) in a runner
// directory contains needle.
func sourceMentions(t *testing.T, dir, needle string) bool {
	t.Helper()
	for _, p := range topLevelSources(t, dir) {
		name := filepath.Base(p)
		switch filepath.Ext(name) {
		case ".cu", ".cuh", ".cc", ".h", ".go":
		default:
			continue
		}
		if strings.HasSuffix(name, "_test.cc") || strings.HasSuffix(name, "_test.go") || name == "device_fold.h" {
			continue // the header and its test are not a runner including it
		}
		raw, err := os.ReadFile(p) //nolint:gosec // a path under runners/
		if err != nil {
			t.Fatalf("reading %s: %v", p, err)
		}
		if strings.Contains(string(raw), needle) {
			return true
		}
	}
	return false
}

// TestDeviceFoldAllowSetsAgreeWithTheCLI holds the runners' vendor allow-sets
// (device_fold.h: nvidiaResources / amdResources) to pkg/localrun's
// vendorResources table.
//
// The bare-metal CLI reads the same profile a cluster does and maps a resource
// name to a vendor to decide which device flags to pass; a runner reads the
// same names, injected as BURNIN_RESOURCE_LIMITS, to decide how many devices it
// was allocated. A name the CLI treats as an accelerator that a runner refuses
// as unrecognised — or the reverse — is one profile meaning two things across
// the two dispatchers, which is precisely the failure the shared vocabulary
// exists to prevent. Read from the source because the header is C++.
func TestDeviceFoldAllowSetsAgreeWithTheCLI(t *testing.T) {
	raw, err := os.ReadFile(deviceFoldHeader)
	if err != nil {
		t.Fatalf("reading %s: %v", deviceFoldHeader, err)
	}
	// inline VendorResources nvidiaResources() { return {"nvidia.com/", {"nvidia.com/gpu"}, {"nvidia.com/mig-"}}; }
	re := regexp.MustCompile(`inline VendorResources \w+Resources\(\) \{ return \{"([^"]+)", \{([^}]*)\}, \{([^}]*)\}\}; \}`)
	matches := re.FindAllStringSubmatch(string(raw), -1)
	if len(matches) == 0 {
		t.Fatalf("found no vendor allow-set in %s; the pattern this guard reads has moved", deviceFoldHeader)
	}
	var headerExact, headerPrefixes []string
	quoted := regexp.MustCompile(`"([^"]+)"`)
	for _, m := range matches {
		domain := m[1]
		for _, q := range quoted.FindAllStringSubmatch(m[2], -1) {
			if !strings.HasPrefix(q[1], domain) {
				t.Errorf("%s: exact name %q is not under its own vendor domain %q", deviceFoldHeader, q[1], domain)
			}
			headerExact = append(headerExact, q[1])
		}
		for _, q := range quoted.FindAllStringSubmatch(m[3], -1) {
			if !strings.HasPrefix(q[1], domain) {
				t.Errorf("%s: prefix %q is not under its own vendor domain %q", deviceFoldHeader, q[1], domain)
			}
			headerPrefixes = append(headerPrefixes, q[1])
		}
	}
	sort.Strings(headerExact)
	sort.Strings(headerPrefixes)
	if cli := localrun.VendorResourceNames(); strings.Join(headerExact, ",") != strings.Join(cli, ",") {
		t.Errorf("device_fold.h exact allow-set %v and pkg/localrun.VendorResourceNames %v differ; "+
			"the two dispatchers would read one profile's accelerator request as two different things", headerExact, cli)
	}
	// Prefixes too: a MIG-sliced profile (nvidia.com/mig-1g.5gb: 7) that the
	// runner counts as seven instances must not be a profile the CLI reads as
	// "no accelerator" and runs with no device at all.
	if cli := localrun.VendorResourcePrefixes(); strings.Join(headerPrefixes, ",") != strings.Join(cli, ",") {
		t.Errorf("device_fold.h prefix allow-set %v and pkg/localrun.VendorResourcePrefixes %v differ; "+
			"a MIG profile would mean instances to the runner and nothing to the CLI", headerPrefixes, cli)
	}
}

// TestGoClaimClassesAgreeWithDeviceFold holds the Go runners' DRA claim
// classes (hack/runnerlib/runnerlib.go.src: nvidiaClaimClasses /
// amdClaimClasses) to device_fold.h's. A class the C++ runners count that a Go
// runner ignores, or refuses, is one pod whose budget means two things
// depending on which language reads it. Read from the source because the Go
// tables live in a stamp that every runner package carries as package main.
func TestGoClaimClassesAgreeWithDeviceFold(t *testing.T) {
	header, err := os.ReadFile(deviceFoldHeader)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := os.ReadFile(runnerlibSrc)
	if err != nil {
		t.Fatal(err)
	}
	quoted := regexp.MustCompile(`"([^"]*)"`)
	list := func(s string) string {
		var out []string
		for _, q := range quoted.FindAllStringSubmatch(s, -1) {
			out = append(out, q[1])
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	read := func(src []byte, re *regexp.Regexp) map[string]string {
		out := map[string]string{}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			out[m[1]] = m[2] + " counted=" + list(m[3]) + " ignored=" + list(m[4])
		}
		return out
	}
	cxx := read(header, regexp.MustCompile(`inline VendorClaimClasses (\w+)ClaimClasses\(\) \{\s*return \{("[^"]*"), \{([^}]*)\},\s*\{([^}]*)\}\};`))
	gosrc := read(stamp, regexp.MustCompile(`func (\w+)ClaimClasses\(\) claimClasses \{\s*return claimClasses\{("[^"]*"), (?:\[\]string\{([^}]*)\}|nil), (?:\[\]string\{([^}]*)\}|nil)\}`))
	if len(cxx) != 2 || len(gosrc) != 2 {
		t.Fatalf("expected the nvidia and amd claim classes in both sources; header %v, stamp %v — the pattern this guard reads has moved", cxx, gosrc)
	}
	for vendor, want := range cxx {
		if got := gosrc[vendor]; got != want {
			t.Errorf("%sClaimClasses: device_fold.h has %s, runnerlib.go.src has %s; the C++ and Go runners would budget one claim differently", vendor, want, got)
		}
	}
}

// TestDeviceFoldTablesAgreeWithTheRegistry reads every runner's fold table and
// asserts each Min/Max/Sum entry agrees with the registry's Aggregation for
// the key's canonical name — so a runner cannot decide, privately, that a floor
// is a ceiling.
//
// Two dimensions, deliberately: Aggregation is ACROSS WINDOWS, the table is
// ACROSS DEVICES, and they agree exactly where Aggregation names a direction
// (Min, Max, Sum). A registered Last metric is the class where Aggregation
// says nothing about direction — a lifetime counter such as remappedRows is
// Last across windows and SUMS across devices; a label is Last and is emitted Once
// — so a Last metric is not checked against the table's direction, and an
// unregistered key is not checked at all (nothing declared it). Once entries
// are never checked.
//
// The table is `static const burnin::devices::FoldRule kDeviceFold[] = { {"raw_key", Fold::Min}, … };`
// in the runner's own source. A runner that includes the header must declare
// one that this guard can read — a converted runner whose table yields no
// entries would pass vacuously, and a floor could be declared a ceiling in
// private.
func TestDeviceFoldTablesAgreeWithTheRegistry(t *testing.T) {
	entry := regexp.MustCompile(`\{"([a-z0-9_]+)",\s*(?:burnin::)?(?:devices::)?Fold::(Min|Max|Sum|Once)\}`)

	// noFoldTable holds the CONVERTED runners that carry device_fold.h and
	// call it purely for the allocation BUDGET CHECK, never for a per-device
	// fold. memory-bw: nvbandwidth already iterates every visible device on its own, so
	// memory-bw's conversion is parseBudget/planIteration around the
	// invocation, and there is nothing here for kDeviceFold to declare
	// (docs/dev/multi-device.md, #431). Every other CONVERTED runner must still
	// declare a checkable table.
	noFoldTable := map[string]bool{
		"memory-bw": true,
		// One collective over every allocated device produces ONE bus
		// bandwidth for the clique, not a reading per device to fold; the
		// header is there for parseBudget/planIteration (#670).
		"nccl-rocm": true,
		// The same, for the NVIDIA image's Node scope (#406).
		"nccl": true,
	}

	found := 0
	for _, d := range runnerDirs(t) {
		if err := statRunnerFile(t, d, "device_fold.h"); err != nil {
			continue
		}
		includes := sourceMentions(t, d, `#include "device_fold.h"`)
		perDir := 0
		for _, p := range topLevelSources(t, d) {
			name := filepath.Base(p)
			if strings.HasSuffix(name, "_test.cc") || name == "device_fold.h" {
				continue
			}
			switch filepath.Ext(name) {
			case ".cu", ".cuh", ".cc", ".h":
			default:
				continue
			}
			raw, err := os.ReadFile(p) //nolint:gosec // a path under runners/
			if err != nil {
				t.Fatal(err)
			}
			body := string(raw)
			if !strings.Contains(body, "kDeviceFold") {
				continue
			}
			kind, _ := kindForDir(d)
			for _, m := range entry.FindAllStringSubmatch(body, -1) {
				found++
				perDir++
				// Through the real parser for the runner's kind, so an alias
				// table entry is honoured the way it is at harvest time.
				parsed := runner.Parse(string(kind), m[1]+"=1\n", 0)
				canonical := ""
				for k := range parsed.Metrics {
					canonical = k
				}
				if canonical == "" {
					t.Errorf("%s/%s: fold-table key %q did not parse to a metric name", d, name, m[1])
					continue
				}
				want := map[string]contract.Aggregation{
					"Min": contract.AggMin, "Max": contract.AggMax, "Sum": contract.AggSum,
				}[m[2]]
				if m[2] == "Once" {
					continue
				}
				reg, registered := contract.Lookup(canonical)
				if !registered || reg.Aggregation == contract.AggLast || reg.Aggregation == contract.AggAttribution {
					continue // no direction to agree with; see the doc comment
				}
				got := reg.Aggregation
				if got != want {
					t.Errorf("%s/%s folds %q (%s) as %s across devices but the registry aggregates it %s across windows; "+
						"the direction is the metric's, declared once beside its name — fix the table or the registry, not both",
						d, name, m[1], canonical, m[2], got)
				}
			}
		}
		if includes && perDir == 0 && !noFoldTable[d] {
			t.Errorf("%s includes device_fold.h but declares no kDeviceFold table this guard can read "+
				"(`{\"raw_key\", Fold::Min}` entries); a converted runner's fold direction must be checkable here, "+
				"or a floor can be declared a ceiling in private", d)
		}
	}
	t.Logf("checked %d fold-table entries", found)
}
