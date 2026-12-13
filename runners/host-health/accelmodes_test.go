// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// withModes returns a GPU fixture row that also answers the mode fields.
func withModes(g map[string]string, mig, virt string) map[string]string {
	out := map[string]string{}
	for k, v := range g {
		out[k] = v
	}
	out[fMIGMode] = mig
	out[fVirtualizationMode] = virt
	return out
}

// withConfCompute answers `nvidia-smi conf-compute -f` with the given output
// and delegates every --query-gpu call to base.
func withConfCompute(base commandRunner, ccOut string) commandRunner {
	return func(ctx context.Context, name string, args []string) (string, error) {
		if len(args) > 0 && args[0] == "conf-compute" {
			if ccOut == "" {
				return "", errors.New("conf-compute: not supported")
			}
			return ccOut, nil
		}
		return base(ctx, name, args)
	}
}

// amdPartitionCard adds an amdgpu card with partition files under a sysfs root.
// An empty mode means the file is absent.
func amdPartitionCard(t *testing.T, root, card, compute, memory string) {
	t.Helper()
	device := filepath.Join(root, "class", "drm", card, "device")
	if err := os.MkdirAll(device, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "bus", "pci", "drivers", amdDriver)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(device, "driver")); err != nil {
		t.Fatal(err)
	}
	if compute != "" {
		mustWrite(t, filepath.Join(device, "current_compute_partition"), compute+"\n")
	}
	if memory != "" {
		mustWrite(t, filepath.Join(device, "current_memory_partition"), memory+"\n")
	}
}

type modeRun struct {
	code int
	out  string
	res  runner.Result
}

func runModes(t *testing.T, f *e2eFixture) modeRun {
	t.Helper()
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	return modeRun{code: code, out: buf.String(), res: runner.Parse("host-health", buf.String(), code)}
}

func (r modeRun) has(t *testing.T, lines ...string) {
	t.Helper()
	for _, want := range lines {
		if !strings.Contains(r.out, want+"\n") {
			t.Errorf("output missing %q:\n%s", want, r.out)
		}
	}
}

// emits reports whether a line of the output starts with prefix. A substring
// match would find cc_mode= inside ecc_mode=.
func (r modeRun) emits(prefix string) bool {
	return strings.Contains("\n"+r.out, "\n"+prefix)
}

func (r modeRun) refused(t *testing.T, undeclared string) {
	t.Helper()
	if r.code != exitError {
		t.Fatalf("exit = %d, want %d (refused, unjudged)\n%s", r.code, exitError, r.out)
	}
	if r.res.Verdict != runner.VerdictError {
		t.Errorf("verdict = %q, want Error — an undeclared mode must never pass, skip or fail", r.res.Verdict)
	}
	r.has(t, keyModesUndeclared+"="+undeclared, "node_ready=false")
	if !strings.Contains(r.res.Message, "not declared by the profile") || !strings.Contains(r.res.Message, envAcceleratorModes) {
		t.Errorf("message does not say what was undeclared or how to declare it: %q", r.res.Message)
	}
}

func (r modeRun) passed(t *testing.T) {
	t.Helper()
	if r.code != exitPass {
		t.Fatalf("exit = %d, want 0\n%s", r.code, r.out)
	}
	if r.emits(keyModesUndeclared + "=") {
		t.Errorf("a passing run reported undeclared modes:\n%s", r.out)
	}
}

func TestMIGEnabledIsRefusedByDefault(t *testing.T) {
	f := newE2EFixture(t, withModes(healthyGPU(), "Enabled", "None"), "0")
	r := runModes(t, f)
	r.refused(t, "mig:enabled")
	r.has(t, "mig_mode=enabled", "virtualization_mode=none")
	if !strings.Contains(r.res.Message, "mig:enabled") {
		t.Errorf("message does not name the mode: %q", r.res.Message)
	}
}

func TestMIGEnabledPassesWhenTheProfileDeclaresIt(t *testing.T) {
	f := newE2EFixture(t, withModes(healthyGPU(), "Enabled", "None"), "0")
	f.cfg.acceleratorModes = "mig=enabled"
	r := runModes(t, f)
	r.passed(t)
	r.has(t, "mig_mode=enabled")
}

// GB10 has no MIG. "[N/A]" is the driver saying so, and the part is a whole
// device: refusing it under the default declaration would refuse every Spark.
func TestAPartWithoutMIGIsAWholeDevice(t *testing.T) {
	f := newE2EFixture(t, withModes(sparkGPU(), "[N/A]", "None"), "0")
	r := runModes(t, f)
	r.passed(t)
	r.has(t, "mig_mode=unsupported")
}

func TestABoardMixingMIGModesIsRefusedAndSaysWhich(t *testing.T) {
	a := withModes(healthyGPU(), "Disabled", "None")
	b := withModes(healthyGPU(), "Enabled", "None")
	b[fIndex] = "1"
	f := newE2EFixture(t, a, "0")
	f.cfg.run = fakeSMI(a, b)
	r := runModes(t, f)
	r.refused(t, "mig:enabled")
	r.has(t, "mig_mode=disabled+enabled")
}

// One GPU whose mode cannot be read leaves the node's mode UNKNOWN: it is
// omitted, and an omission refuses nothing.
func TestAnUnreadableModeIsOmittedNotGuessed(t *testing.T) {
	a := withModes(healthyGPU(), "Disabled", "None")
	b := withModes(healthyGPU(), "Insufficient Permissions", "None")
	b[fIndex] = "1"
	f := newE2EFixture(t, a, "0")
	f.cfg.run = fakeSMI(a, b)
	r := runModes(t, f)
	r.passed(t)
	if r.emits("mig_mode=") {
		t.Errorf("a partially read MIG mode was reported:\n%s", r.out)
	}
}

// A driver that knows none of the mode fields (every existing fixture) loses
// the modes and nothing else.
func TestADriverWithoutModeFieldsStillPasses(t *testing.T) {
	r := runModes(t, newE2EFixture(t, healthyGPU(), "0"))
	r.passed(t)
	for _, k := range []string{"mig_mode=", "cc_mode=", "virtualization_mode="} {
		if r.emits(k) {
			t.Errorf("%s reported without being read:\n%s", k, r.out)
		}
	}
}

func TestVirtualizationModes(t *testing.T) {
	for _, tc := range []struct {
		smi, want string
		refused   bool
	}{
		{"None", "none", false},
		{"Pass-Through", "passthrough", false},
		{"VGPU", "vgpu", true},
		{"Host VGPU", "hostvgpu", true},
	} {
		t.Run(tc.smi, func(t *testing.T) {
			f := newE2EFixture(t, withModes(healthyGPU(), "Disabled", tc.smi), "0")
			r := runModes(t, f)
			r.has(t, "virtualization_mode="+tc.want)
			if tc.refused {
				r.refused(t, "virtualization:"+tc.want)
			} else {
				r.passed(t)
			}
		})
	}
}

func TestVGPUPassesWhenDeclared(t *testing.T) {
	f := newE2EFixture(t, withModes(healthyGPU(), "Disabled", "VGPU"), "0")
	f.cfg.acceleratorModes = "virtualization=vgpu"
	runModes(t, f).passed(t)
}

func TestConfidentialComputing(t *testing.T) {
	for _, tc := range []struct {
		name, out, declared, want string
		refused                   bool
	}{
		{"on, undeclared", "CC status: ON\n", "", "on", true},
		{"devtools, undeclared", "CC status: DEVTOOLS\n", "", "devtools", true},
		{"off", "CC status: OFF\n", "", "off", false},
		{"on, declared", "CC status: ON\n", "cc=on", "on", false},
		{"on, declared any", "CC status: ON\n", "cc=any", "on", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := withModes(healthyGPU(), "Disabled", "None")
			f := newE2EFixture(t, g, "0")
			f.cfg.run = withConfCompute(fakeSMI(g), tc.out)
			f.cfg.acceleratorModes = tc.declared
			r := runModes(t, f)
			r.has(t, "cc_mode="+tc.want)
			if tc.refused {
				r.refused(t, "cc:"+tc.want)
			} else {
				r.passed(t)
			}
		})
	}
}

// A driver with no conf-compute subcommand has said nothing about CC.
func TestNoConfComputeIsNotCCOff(t *testing.T) {
	g := withModes(healthyGPU(), "Disabled", "None")
	f := newE2EFixture(t, g, "0")
	f.cfg.run = withConfCompute(fakeSMI(g), "")
	r := runModes(t, f)
	r.passed(t)
	if r.emits("cc_mode=") {
		t.Errorf("cc_mode reported without being read:\n%s", r.out)
	}
}

func TestAMDPartitions(t *testing.T) {
	for _, tc := range []struct {
		name, compute, memory, declared, undeclared string
	}{
		{"SPX/NPS1 is the default", "SPX", "NPS1", "", ""},
		{"CPX is refused", "CPX", "NPS1", "", "computePartition:cpx"},
		{"NPS4 is refused", "SPX", "NPS4", "", "memoryPartition:nps4"},
		{"both are refused together", "CPX", "NPS4", "", "computePartition:cpx,memoryPartition:nps4"},
		{"declared", "CPX", "NPS4", "computePartition=cpx,memoryPartition=nps4|nps1", ""},
		{"a part with no partitioning", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2EFixture(t, nil, "0")
			amdPartitionCard(t, f.cfg.sysfsRoot, "card0", tc.compute, tc.memory)
			amdPartitionCard(t, f.cfg.sysfsRoot, "card1", tc.compute, tc.memory)
			f.cfg.acceleratorModes = tc.declared
			r := runModes(t, f)
			if tc.compute != "" {
				r.has(t, "compute_partition="+strings.ToLower(tc.compute), "memory_partition="+strings.ToLower(tc.memory))
			} else if r.emits("compute_partition=") || r.emits("memory_partition=") {
				t.Errorf("a part with no partition files reported a partition:\n%s", r.out)
			}
			if tc.undeclared == "" {
				r.passed(t)
			} else {
				r.refused(t, tc.undeclared)
			}
		})
	}
}

// In CPX several DRM nodes can resolve to one PCI device; it is read once.
func TestAMDPartitionsDeduplicateByDevice(t *testing.T) {
	root := t.TempDir()
	amdPartitionCard(t, root, "card0", "CPX", "NPS1")
	if err := os.MkdirAll(filepath.Join(root, "class", "drm", "card1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "class", "drm", "card0", "device"),
		filepath.Join(root, "class", "drm", "card1", "device")); err != nil {
		t.Fatal(err)
	}
	s := modeSample{}
	probeAMDPartitions(root, s)
	if got := s[dimComputePartition]; !slices.Equal(got, []string{"cpx"}) {
		t.Errorf("compute partitions = %v, want [cpx]", got)
	}
}

func TestAMDPartitionGarbageIsUnknown(t *testing.T) {
	root := t.TempDir()
	amdPartitionCard(t, root, "card0", "SPX", "NPS1")
	amdPartitionCard(t, root, "card1", "WHATEVER", "NPS1")
	s := modeSample{}
	probeAMDPartitions(root, s)
	if _, ok := s[dimComputePartition]; ok {
		t.Errorf("a partially readable compute partition was reported: %v", s)
	}
	if got := s[dimMemoryPartition]; !slices.Equal(got, []string{"nps1"}) {
		t.Errorf("memory partitions = %v, want [nps1]", got)
	}
}

// A measured fault is a fact about the part in any mode; it is not converted
// into a refusal, and the undeclared mode is still recorded beside it.
func TestAFaultOutranksAnUndeclaredMode(t *testing.T) {
	g := withModes(healthyGPU(), "Enabled", "None")
	g[fECCUncAgg] = "2"
	r := runModes(t, newE2EFixture(t, g, "0"))
	if r.code != exitFail {
		t.Fatalf("exit = %d, want %d\n%s", r.code, exitFail, r.out)
	}
	r.has(t, keyModesUndeclared+"=mig:enabled")
}

func TestAMalformedDeclarationIsAnError(t *testing.T) {
	for _, raw := range []string{
		"mig",                       // no value
		"mig=",                      // empty value
		"mig=on",                    // not a MIG mode
		"partition=cpx",             // unknown dimension
		"mig=enabled,mig=disabled",  // twice
		"computePartition=cpx|nps4", // a memory mode under compute
	} {
		t.Run(raw, func(t *testing.T) {
			f := newE2EFixture(t, withModes(healthyGPU(), "Disabled", "None"), "0")
			f.cfg.acceleratorModes = raw
			r := runModes(t, f)
			if r.code != exitError {
				t.Fatalf("exit = %d, want %d for %q\n%s", r.code, exitError, raw, r.out)
			}
			if !strings.Contains(r.res.Message, envAcceleratorModes) {
				t.Errorf("message does not name the variable: %q", r.res.Message)
			}
		})
	}
}

func TestParseModePolicy(t *testing.T) {
	p, err := parseModePolicy(" mig = enabled | disabled , virtualization=any ")
	if err != nil {
		t.Fatal(err)
	}
	if !p[dimMIG]["enabled"] || !p[dimMIG]["disabled"] {
		t.Errorf("mig = %v", p[dimMIG])
	}
	d, _ := dimensionNamed(dimVirtualization)
	for _, v := range d.values {
		if !p[dimVirtualization][v] {
			t.Errorf("virtualization=any did not accept %q", v)
		}
	}
	// Unlisted dimensions keep their whole-device defaults.
	if !p[dimCC]["off"] || p[dimCC]["on"] {
		t.Errorf("cc = %v, want the default {off}", p[dimCC])
	}
	if !p[dimComputePartition]["spx"] || len(p[dimComputePartition]) != 1 {
		t.Errorf("computePartition = %v, want the default {spx}", p[dimComputePartition])
	}
}

func TestParseCCStatus(t *testing.T) {
	for in, want := range map[string]string{
		"CC status: ON\n":                   "on",
		"CC status: OFF":                    "off",
		"CC Mode: DevTools\n":               "devtools",
		"something else\nCC status: ON\n":   "on",
		"CC status: maybe\n":                "",
		"Confidential Compute: unsupported": "",
		"":                                  "",
	} {
		got, ok := parseCCStatus(in)
		if got != want || ok != (want != "") {
			t.Errorf("parseCCStatus(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

// Every mode key reaches the operator as a registered Evidence LABEL: a gate on
// one would compare a word as a float64 and fail closed forever. Declaring the
// mode is BURNIN_ACCELERATOR_MODES's job, not a threshold's.
func TestModeMetricsAreRegisteredLabels(t *testing.T) {
	g := withModes(healthyGPU(), "Enabled", "VGPU")
	f := newE2EFixture(t, g, "0")
	f.cfg.run = withConfCompute(fakeSMI(g), "CC status: ON\n")
	amdPartitionCard(t, f.cfg.sysfsRoot, "card0", "CPX", "NPS4")
	r := runModes(t, f)

	if len(r.res.InvalidNames) != 0 {
		t.Errorf("invalid names: %v", r.res.InvalidNames)
	}
	for _, name := range []string{
		"migMode", "ccMode", "virtualizationMode", "computePartition", "memoryPartition",
		"acceleratorModesUndeclared",
	} {
		v, ok := r.res.Printed()[name]
		if !ok {
			t.Errorf("%s not emitted:\n%s", name, r.out)
			continue
		}
		if _, err := strconv.ParseFloat(v, 64); err == nil {
			t.Errorf("%s = %q parses as a number; it is a label", name, v)
		}
		m, ok := contract.Lookup(name)
		if !ok {
			t.Errorf("%s is not registered in pkg/contract", name)
			continue
		}
		if m.ThresholdUse != contract.ThresholdUseEvidence || contract.SafeToThresholdOn(name) {
			t.Errorf("%s must be registered as Evidence (not safe to threshold on)", name)
		}
	}
	if got := r.res.Printed()["acceleratorModesUndeclared"]; got !=
		"mig:enabled,cc:on,virtualization:vgpu,computePartition:cpx,memoryPartition:nps4" {
		t.Errorf("acceleratorModesUndeclared = %q", got)
	}
}

// The vocabulary is a copy of pkg/contract's, because this image cannot import
// it. A drift would make the runner and the plan-time check judge one node
// differently.
func TestModeVocabularyMatchesTheContract(t *testing.T) {
	if envAcceleratorModes != contract.EnvAcceleratorModes {
		t.Errorf("env %q, contract %q", envAcceleratorModes, contract.EnvAcceleratorModes)
	}
	if len(modeDimensions) != len(contract.AcceleratorModeDimensions) {
		t.Fatalf("%d dimensions here, %d in pkg/contract", len(modeDimensions), len(contract.AcceleratorModeDimensions))
	}
	for i, d := range modeDimensions {
		c := contract.AcceleratorModeDimensions[i]
		if d.name != c.Name || !slices.Equal(d.values, c.Values) || !slices.Equal(d.defaults, c.Defaults) {
			t.Errorf("dimension %d: runner %+v, contract %+v", i, d, c)
		}
		if got := runner.Parse("host-health", d.key+"=x\n", 0).Metrics[c.Metric]; got != "x" {
			t.Errorf("%s does not canonicalise to %s", d.key, c.Metric)
		}
		if len(d.equivalent) != len(c.Equivalent) {
			t.Errorf("%s equivalents differ: %v vs %v", d.name, d.equivalent, c.Equivalent)
		}
		for k, v := range c.Equivalent {
			if d.equivalent[k] != v {
				t.Errorf("%s equivalents differ: %v vs %v", d.name, d.equivalent, c.Equivalent)
			}
		}
	}
	// And the same policy text refuses the same observations.
	observed := modeSample{dimMIG: {"enabled"}, dimCC: {"on"}, dimMemoryPartition: {"nps1", "nps4"}}
	for _, raw := range []string{"", "mig=enabled", "cc=any,memoryPartition=nps4|nps1"} {
		mine, err := parseModePolicy(raw)
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := contract.ParseAcceleratorModePolicy(raw)
		if err != nil {
			t.Fatal(err)
		}
		if a, b := undeclaredModes(observed, mine), theirs.Undeclared(observed); !slices.Equal(a, b) {
			t.Errorf("policy %q: runner refuses %v, contract refuses %v", raw, a, b)
		}
	}
}
