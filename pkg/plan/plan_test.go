// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func ptr[T any](v T) *T { return &v }

// The property that made this package worth extracting: a profile entry with
// no variants plans EXACTLY as it did before variants existed. Both
// dispatchers call this, so a regression here changes what every profile
// written before the feature means.
func TestExpandVariants_NoVariantsIsOneTestUnchanged(t *testing.T) {
	spec := api.BurnInTestSpec{Kind: api.KindComputeSmoke, DurationSeconds: 120}
	got := ExpandVariants("gemm", spec, true, nil)

	if len(got) != 1 {
		t.Fatalf("got %d tests, want exactly 1", len(got))
	}
	if got[0].Name != "gemm" {
		t.Errorf("name = %q, want the entry's own name unsuffixed — a test that gained a suffix would "+
			"change result identity for every profile written before variants existed", got[0].Name)
	}
	if got[0].Axes != nil {
		t.Errorf("Axes = %v, want nil: a test with no variants has no labels to group by, and an empty "+
			"map would deliver as one", got[0].Axes)
	}
	if got[0].Parent != "" {
		t.Errorf("Parent = %q, want empty — nothing expanded this entry", got[0].Parent)
	}
	if !got[0].Required {
		t.Error("Required did not survive")
	}
}

// An unset scope becomes Node HERE, before expansion, so every cell inherits
// it. The apiserver defaults it in a cluster; a suite file read off a laptop
// never went near an apiserver, and the two dispatchers must still agree about
// what the same document means.
func TestExpandVariants_DefaultsScopeBeforeExpanding(t *testing.T) {
	cells := ExpandVariants("t", api.BurnInTestSpec{Kind: api.KindCustom}, true,
		[]api.TestVariant{{Name: "a"}, {Name: "b"}})

	for _, c := range cells {
		if c.Spec.Scope != api.ScopeNode {
			t.Errorf("%s: scope = %q, want %q", c.Name, c.Spec.Scope, api.ScopeNode)
		}
	}
	if got := ExpandVariants("t", api.BurnInTestSpec{Kind: api.KindCustom}, true, nil); got[0].Spec.Scope != api.ScopeNode {
		t.Errorf("unexpanded scope = %q, want %q", got[0].Spec.Scope, api.ScopeNode)
	}
}

// Thresholds REPLACE, never merge — see TestVariant.Thresholds. A merged gate
// the author believed replaced is the worst kind of verdict this project can
// produce, because there is nothing in the profile to read that explains it.
func TestExpandVariants_ThresholdsReplaceAndNilInherits(t *testing.T) {
	parent := api.BurnInTestSpec{
		Kind:       api.KindComputeSmoke,
		Thresholds: []api.Threshold{{Metric: "nonfiniteCount", Comparison: api.EQ, Value: "0"}},
	}
	cells := ExpandVariants("gemm", parent, true, []api.TestVariant{
		{Name: "fp4", Thresholds: []api.Threshold{{Metric: "achievedTflops", Comparison: api.GTE, Value: "700"}}},
		{Name: "bf16"},
		{Name: "none", Thresholds: []api.Threshold{}},
	})

	if len(cells) != 3 {
		t.Fatalf("got %d cells, want 3", len(cells))
	}
	if m := cells[0].Spec.Thresholds; len(m) != 1 || m[0].Metric != "achievedTflops" {
		t.Errorf("fp4 thresholds = %+v, want ONLY its own — a retained parent gate is invisible in the profile", m)
	}
	if m := cells[1].Spec.Thresholds; len(m) != 1 || m[0].Metric != "nonfiniteCount" {
		t.Errorf("bf16 thresholds = %+v, want the parent's inherited (nil overlay inherits)", m)
	}
	if m := cells[2].Spec.Thresholds; len(m) != 0 {
		t.Errorf("an empty non-nil overlay means NO thresholds, got %+v", m)
	}
}

// The nil-Runner case that panicked the reconciler on the first profile
// anybody wrote: a built-in kind resolves its image from pkg/runnerimages, so
// its author has nothing to put in `runner:` — and overlaying env or args is
// the canonical use of the feature.
func TestExpandVariants_OverlayingEnvOnATestWithNoRunnerBlock(t *testing.T) {
	cells := ExpandVariants("t", api.BurnInTestSpec{Kind: api.KindComputeSmoke}, true, []api.TestVariant{
		{Name: "one", Env: []corev1.EnvVar{{Name: "X", Value: "1"}}},
		{Name: "two", Args: []string{"--flag"}},
	})

	if cells[0].Spec.Runner == nil || len(cells[0].Spec.Runner.Env) != 1 {
		t.Fatalf("env overlay did not create a runner block: %+v", cells[0].Spec.Runner)
	}
	if cells[1].Spec.Runner == nil || len(cells[1].Spec.Runner.Args) != 1 {
		t.Fatalf("args overlay did not create a runner block: %+v", cells[1].Spec.Runner)
	}
}

// Each cell is deep-copied, so an overlay cannot reach back into the parent
// and the SECOND cell cannot inherit the FIRST's edits — which would make a
// sweep silently measure the wrong thing in every cell after the first.
func TestExpandVariants_CellsDoNotShareState(t *testing.T) {
	parent := api.BurnInTestSpec{
		Kind:   api.KindComputeSmoke,
		Runner: &api.RunnerSpec{Env: []corev1.EnvVar{{Name: "SHARED", Value: "parent"}}},
	}
	cells := ExpandVariants("t", parent, true, []api.TestVariant{
		{Name: "a", DurationSeconds: ptr(int32(60))},
		{Name: "b"},
	})

	if cells[1].Spec.DurationSeconds == 60 {
		t.Error("cell b inherited cell a's duration overlay — the cells share state")
	}
	cells[0].Spec.Runner.Env[0].Value = "mutated"
	if parent.Runner.Env[0].Value != "parent" {
		t.Error("mutating a cell reached back into the parent spec")
	}
	if cells[1].Spec.Runner.Env[0].Value != "parent" {
		t.Error("mutating cell a reached into cell b")
	}
}

// Axes are COPIED onto the cell, never shared with the variant they came from.
func TestExpandVariants_AxesAreCopiedNotShared(t *testing.T) {
	v := api.TestVariant{Name: "fp4", Axes: map[string]string{"precision": "fp4"}}
	cells := ExpandVariants("gemm", api.BurnInTestSpec{Kind: api.KindComputeSmoke}, true, []api.TestVariant{v})

	cells[0].Axes["precision"] = "mutated"
	if v.Axes["precision"] != "fp4" {
		t.Error("the cell's axes alias the variant's map; a pinned plan must not point back at its source")
	}
	if cells[0].Parent != "gemm" {
		t.Errorf("Parent = %q, want the entry it expanded from — recorded, not recovered by splitting the "+
			"name, which is wrong silently for a test called \"gemm-sweep\"", cells[0].Parent)
	}
}

func TestEnvSafeAxis(t *testing.T) {
	for _, c := range []struct {
		axis string
		want bool
	}{
		{"precision", true},
		{"messageBytes", true},
		{"class_2", true},
		{"_leading", true},
		{"", false},
		{"has-hyphen", false},
		{"has.dot", false},
		{"9leading", false},
		{"has space", false},
	} {
		if got := EnvSafeAxis(c.axis); got != c.want {
			t.Errorf("EnvSafeAxis(%q) = %v, want %v", c.axis, got, c.want)
		}
	}
}

// The env rendering is the half a RUNNER sees, and it must be deterministic:
// an unsorted map would make two identical plans produce two different
// container specs, and a diff of a pod against itself is one nobody can act on.
func TestVariantEnv(t *testing.T) {
	got := VariantEnv(map[string]string{"precision": "fp4", "class": "smoke", "bad-name": "x"})

	want := []EnvVar{
		{Name: "BURNIN_VARIANT_CLASS", Value: "smoke"},
		{Name: "BURNIN_VARIANT_PRECISION", Value: "fp4"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v — an axis whose name cannot become a variable is SKIPPED, never mangled", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %+v, want %+v (sorted by axis name)", i, got[i], want[i])
		}
	}
	if VariantEnv(nil) != nil {
		t.Error("no axes must render no variables, not an empty slice a caller might iterate into a set")
	}
}

// nccl's `collective` axis is a real, shipped consumer of this name. Spelled
// out here so a change to the prefix fails beside the runner that reads it.
func TestVariantEnvName(t *testing.T) {
	if got := VariantEnvName("collective"); got != "BURNIN_VARIANT_COLLECTIVE" {
		t.Errorf("VariantEnvName(\"collective\") = %q — runners/nccl reads BURNIN_VARIANT_COLLECTIVE", got)
	}
}

// #296: an axis that cannot reach the runner is refused at plan time, not
// silently skipped, because the cell would run the DEFAULT configuration while
// the run reported it under a distinct label — a confident wrong answer dressed
// as evidence, and worse than a crash.
func TestRefuseUnreachableAxes(t *testing.T) {
	for _, c := range []struct{ name, axis string }{
		{"a hyphen is not legal in an environment variable", "message-bytes"},
		{"nor is a dot", "message.bytes"},
		{"nor may it lead with a digit", "8bytes"},
		{"nor may it be empty", ""},
	} {
		err := RefuseUnreachableAxes([]Test{{Name: "sweep-cell", Axes: map[string]string{c.axis: "v"}}})
		if err == nil {
			t.Errorf("%s: accepted axis %q", c.name, c.axis)
			continue
		}
		if !strings.Contains(err.Error(), "sweep-cell") {
			t.Errorf("%s: the refusal does not name the test: %v", c.name, err)
		}
	}

	ok := []Test{{Name: "t", Axes: map[string]string{"precision": "fp4", "class": "smoke", "measurand": "bandwidth"}}}
	if err := RefuseUnreachableAxes(ok); err != nil {
		t.Errorf("refused the axis names the shipped samples use: %v", err)
	}
}

// The refusal names ONE axis, and the same one every time. Go randomises map
// iteration, and a plan that blames a different axis on each attempt is one
// nobody can act on.
func TestRefuseUnreachableAxes_IsDeterministic(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 30; i++ {
		err := RefuseUnreachableAxes([]Test{{
			Name: "cell",
			Axes: map[string]string{"bad-one": "a", "bad.two": "b", "9bad": "c"},
		}})
		if err == nil {
			t.Fatal("accepted three illegal axes")
		}
		seen[err.Error()] = true
	}
	if len(seen) != 1 {
		t.Errorf("got %d different refusals across 30 runs, want 1: %v", len(seen), seen)
	}
}

func TestCopyAxes(t *testing.T) {
	if CopyAxes(nil) != nil || CopyAxes(map[string]string{}) != nil {
		t.Error("an empty map copies to nil, so an unexpanded test delivers no axes rather than an empty object")
	}
	src := map[string]string{"a": "1"}
	dst := CopyAxes(src)
	dst["a"] = "2"
	if src["a"] != "1" {
		t.Error("CopyAxes returned an alias")
	}
}

// #302: SYSLOG is the only capability a runner may add. The CRD enum refuses
// anything else in-cluster; this is the same refusal for `burnin run`, where
// nothing else stands between a profile and `--cap-add`.
func TestRefuseUnsupportedCapabilities(t *testing.T) {
	withCaps := func(caps ...api.Capability) []Test {
		return []Test{{Name: "hh", Spec: api.BurnInTestSpec{
			Kind:   api.KindHostHealth,
			Runner: &api.RunnerSpec{RunAsUser: ptr(int64(0)), Capabilities: caps},
		}}}
	}
	if err := RefuseUnsupportedCapabilities(withCaps(api.CapabilitySYSLOG)); err != nil {
		t.Errorf("SYSLOG refused: %v", err)
	}
	if err := RefuseUnsupportedCapabilities(withCaps()); err != nil {
		t.Errorf("no capabilities refused: %v", err)
	}
	if err := RefuseUnsupportedCapabilities([]Test{{Name: "bare"}}); err != nil {
		t.Errorf("no runner refused: %v", err)
	}
	for _, c := range []api.Capability{"SYS_ADMIN", "NET_ADMIN", "ALL", "CAP_SYSLOG", "syslog"} {
		err := RefuseUnsupportedCapabilities(withCaps(api.CapabilitySYSLOG, c))
		if err == nil {
			t.Errorf("%q accepted — only SYSLOG may be added", c)
			continue
		}
		if !strings.Contains(err.Error(), string(c)) || !strings.Contains(err.Error(), `test "hh"`) {
			t.Errorf("refusal for %q does not name the value and the test: %v", c, err)
		}
	}
}

func dcgmTest(level string, seconds int32) Test {
	return Test{Name: "dcgm", Spec: api.BurnInTestSpec{
		Kind: api.KindDCGMDiag, DurationSeconds: seconds,
		Runner: &api.RunnerSpec{Env: []corev1.EnvVar{{Name: "BURNIN_DCGM_LEVEL", Value: level}}},
	}}
}

// A level that cannot fit its duration is refused at plan time, naming both.
func TestRefuseDCGMDurationBelowLevel(t *testing.T) {
	refused := []Test{dcgmTest("3", 600), dcgmTest("xlong", 2400), dcgmTest("2", 100), dcgmTest("medium", 149)}
	for _, tc := range refused {
		if err := RefuseDCGMDurationBelowLevel([]Test{tc}, 0); err == nil {
			t.Errorf("level %s with %ds was accepted", tc.Spec.Runner.Env[0].Value, tc.Spec.DurationSeconds)
		}
	}
	accepted := []Test{dcgmTest("3", 900), dcgmTest("4", 2700), dcgmTest("2", 150), dcgmTest("2", 0), dcgmTest("bogus", 5)}
	for _, tc := range accepted {
		if err := RefuseDCGMDurationBelowLevel([]Test{tc}, 0); err != nil {
			t.Errorf("level %s with %ds refused: %v", tc.Spec.Runner.Env[0].Value, tc.Spec.DurationSeconds, err)
		}
	}
	other := Test{Name: "x", Spec: api.BurnInTestSpec{Kind: api.KindComputeSmoke, DurationSeconds: 5}}
	if err := RefuseDCGMDurationBelowLevel([]Test{other}, 0); err != nil {
		t.Errorf("a non-dcgm test was refused: %v", err)
	}
}

// The budget scales with the target's GPU count when it is known.
func TestRefuseDCGMDurationBelowLevel_ScalesWithGPUs(t *testing.T) {
	tc := dcgmTest("2", 300)
	if err := RefuseDCGMDurationBelowLevel([]Test{tc}, 4); err != nil {
		t.Errorf("4 GPUs: %v", err)
	}
	if err := RefuseDCGMDurationBelowLevel([]Test{tc}, 8); err == nil {
		t.Error("8 GPUs with 5m for level 2 accepted; documented figure is 10.5 min")
	}
	want := map[[2]int]time.Duration{
		{2, 0}: 150 * time.Second, {2, 8}: 630 * time.Second, {3, 8}: 35 * time.Minute,
		{4, 8}: 135 * time.Minute, {4, 16}: 270 * time.Minute, {1, 8}: time.Minute,
	}
	for k, d := range want {
		if got := DCGMLevelBudget(k[0], k[1]); got != d {
			t.Errorf("DCGMLevelBudget(%d, %d) = %s, want %s", k[0], k[1], got, d)
		}
	}
}

func TestRefuseMisplacedRedfish(t *testing.T) {
	rf := &api.RedfishSpec{Endpoint: "https://{node}-bmc.example", CredentialsSecret: "bmc"}
	ok := []Test{
		{Name: "oob", Spec: api.BurnInTestSpec{Kind: api.KindRedfishOOB, Redfish: rf}},
		{Name: "oob-node", Spec: api.BurnInTestSpec{Kind: api.KindRedfishOOB, Scope: api.ScopeNode, Redfish: rf}},
		{Name: "health", Spec: api.BurnInTestSpec{Kind: api.KindHostHealth}},
	}
	if err := RefuseMisplacedRedfish(ok); err != nil {
		t.Fatalf("refused a well-formed profile: %v", err)
	}
	for name, spec := range map[string]api.BurnInTestSpec{
		"kind without spec":      {Kind: api.KindRedfishOOB},
		"spec on another kind":   {Kind: api.KindHostHealth, Redfish: rf},
		"spec on a custom image": {Kind: api.KindCustom, Redfish: rf},
		"pair scope":             {Kind: api.KindRedfishOOB, Scope: api.ScopePair, Redfish: rf},
		"plain http":             {Kind: api.KindRedfishOOB, Redfish: &api.RedfishSpec{Endpoint: "http://bmc", CredentialsSecret: "bmc"}},
		"a path":                 {Kind: api.KindRedfishOOB, Redfish: &api.RedfishSpec{Endpoint: "https://bmc/redfish/v1", CredentialsSecret: "bmc"}},
		"user info":              {Kind: api.KindRedfishOOB, Redfish: &api.RedfishSpec{Endpoint: "https://u@bmc", CredentialsSecret: "bmc"}},
		"no secret":              {Kind: api.KindRedfishOOB, Redfish: &api.RedfishSpec{Endpoint: "https://bmc"}},
	} {
		if err := RefuseMisplacedRedfish([]Test{{Name: "t", Spec: spec}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRefuseMisplacedCycle(t *testing.T) {
	rf := &api.RedfishSpec{Endpoint: "https://{node}-bmc.example", CredentialsSecret: "bmc"}
	power := &api.CycleSpec{Method: api.CycleMethodPowerCycle, Cycles: 3, ProbeTest: "fp"}
	reboot := &api.CycleSpec{Method: api.CycleMethodReboot, Cycles: 3, ProbeTest: "fp"}
	flap := &api.CycleSpec{Method: api.CycleMethodLinkFlap, Cycles: 10, Interface: "enp1s0f1"}
	ok := []Test{
		{Name: "power", Spec: api.BurnInTestSpec{Kind: api.KindNodeCycle, Cycle: power, Redfish: rf}},
		{Name: "reboot", Spec: api.BurnInTestSpec{Kind: api.KindNodeCycle, Cycle: reboot}},
		{Name: "flap", Spec: api.BurnInTestSpec{Kind: api.KindNodeCycle, Scope: api.ScopeNode, Cycle: flap}},
		{Name: "health", Spec: api.BurnInTestSpec{Kind: api.KindHostHealth}},
	}
	if err := RefuseMisplacedCycle(ok); err != nil {
		t.Fatalf("refused a well-formed profile: %v", err)
	}
	if err := RefuseMisplacedRedfish(ok); err != nil {
		t.Fatalf("a PowerCycle's spec.redfish was refused: %v", err)
	}
	with := func(c api.CycleSpec, mut func(*api.CycleSpec)) *api.CycleSpec { mut(&c); return &c }
	for name, spec := range map[string]api.BurnInTestSpec{
		"kind without spec":        {Kind: api.KindNodeCycle},
		"spec on another kind":     {Kind: api.KindHostHealth, Cycle: reboot},
		"pair scope":               {Kind: api.KindNodeCycle, Scope: api.ScopePair, Cycle: reboot},
		"zero cycles":              {Kind: api.KindNodeCycle, Cycle: with(*reboot, func(c *api.CycleSpec) { c.Cycles = 0 })},
		"past the ceiling":         {Kind: api.KindNodeCycle, Cycle: with(*reboot, func(c *api.CycleSpec) { c.Cycles = api.MaxCycles + 1 })},
		"reboot without a probe":   {Kind: api.KindNodeCycle, Cycle: with(*reboot, func(c *api.CycleSpec) { c.ProbeTest = "" })},
		"reboot with a reset type": {Kind: api.KindNodeCycle, Cycle: with(*reboot, func(c *api.CycleSpec) { c.ResetType = "PowerCycle" })},
		"flap without interface":   {Kind: api.KindNodeCycle, Cycle: with(*flap, func(c *api.CycleSpec) { c.Interface = "" })},
		"flap of loopback":         {Kind: api.KindNodeCycle, Cycle: with(*flap, func(c *api.CycleSpec) { c.Interface = "lo" })},
		"flap of a path":           {Kind: api.KindNodeCycle, Cycle: with(*flap, func(c *api.CycleSpec) { c.Interface = "../eth0" })},
		"unknown method":           {Kind: api.KindNodeCycle, Cycle: with(*reboot, func(c *api.CycleSpec) { c.Method = "Unplug" })},
		"unknown reset type":       {Kind: api.KindNodeCycle, Redfish: rf, Cycle: with(*power, func(c *api.CycleSpec) { c.ResetType = "Nmi" })},
		"repeated":                 {Kind: api.KindNodeCycle, Cycle: reboot, RepeatCount: func() *int32 { n := int32(2); return &n }()},
		"segmented":                {Kind: api.KindNodeCycle, Cycle: reboot, Soak: &api.SoakSpec{SegmentSeconds: 600}},
		"concurrentWith": {Kind: api.KindNodeCycle, Cycle: power,
			Redfish: &api.RedfishSpec{Endpoint: "https://bmc", CredentialsSecret: "bmc", ConcurrentWith: "soak"}},
	} {
		if err := RefuseMisplacedCycle([]Test{{Name: "t", Spec: spec}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// spec.redfish travels with a PowerCycle only.
	for name, spec := range map[string]api.BurnInTestSpec{
		"power cycle without a BMC": {Kind: api.KindNodeCycle, Cycle: power},
		"reboot with a BMC":         {Kind: api.KindNodeCycle, Cycle: reboot, Redfish: rf},
		"link flap with a BMC":      {Kind: api.KindNodeCycle, Cycle: flap, Redfish: rf},
	} {
		if err := RefuseMisplacedRedfish([]Test{{Name: "t", Spec: spec}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
