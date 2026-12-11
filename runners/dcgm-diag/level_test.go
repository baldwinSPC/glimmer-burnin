package main

import (
	"testing"
	"time"
)

func TestResolveLevel_Explicit(t *testing.T) {
	cases := []struct {
		in       string
		duration time.Duration
		want     int
	}{
		{"1", time.Hour, 1},
		{"4", 0, 4},
		{"4", 45 * time.Minute, 4},
		{"short", 0, 1},
		{"MEDIUM", 0, 2},
		{" long ", 0, 3},
		{"xlong", 0, 4},
	}
	for _, tc := range cases {
		got, source, err := resolveLevel(tc.in, tc.duration)
		if err != nil {
			t.Fatalf("resolveLevel(%q) errored: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("resolveLevel(%q) = %d, want %d", tc.in, got, tc.want)
		}
		if source != "explicit" {
			t.Errorf("resolveLevel(%q) source = %q, want explicit", tc.in, source)
		}
	}
}

// An explicit level is never downgraded to fit a duration too short for it:
// that would turn a level-4 acceptance gate into a level-1 one with nothing in
// the output admitting the substitution. It is refused at plan time instead.
func TestResolveLevel_ExplicitTooShortIsRefused(t *testing.T) {
	cases := []struct {
		in       string
		duration time.Duration
	}{
		{"4", 30 * time.Second},
		{"xlong", 44 * time.Minute},
		{"3", 14 * time.Minute},
		{"long", time.Second},
		{"2", 149 * time.Second},
		{"medium", time.Minute},
		{"1", 59 * time.Second},
	}
	for _, tc := range cases {
		lvl, _, err := resolveLevel(tc.in, tc.duration)
		if err == nil {
			t.Errorf("resolveLevel(%q, %s) = %d, want an error: duration is below the level's budget",
				tc.in, tc.duration, lvl)
		}
	}
}

// Level 1 is what runs with no level and no duration. Profiles rely on this to
// include dcgm-diag as a cheap smoke check, so a change to it must fail here.
func TestDefaultLevelWhenDurationUnset(t *testing.T) {
	lvl, source, err := resolveLevel("", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lvl != 1 || defaultLevel != 1 {
		t.Errorf("unset level and duration ran level %d (defaultLevel %d), want 1", lvl, defaultLevel)
	}
	if source != "derived" {
		t.Errorf("source = %q, want derived", source)
	}
	spec, err := resolveRun("", "", 0)
	if err != nil || spec.arg != "1" {
		t.Errorf("resolveRun with nothing set = %+v, %v; want -r 1", spec, err)
	}
	// With no duration the runner bounds itself at 4x the level's budget.
	if got := 4 * levelBudget(lvl); got != 4*time.Minute {
		t.Errorf("unset-duration bound = %s, want 4m0s", got)
	}
}

// The budgets are NVIDIA's published figures (see levelBudgets); pin them so a
// change has to be a deliberate edit against the cited source.
func TestLevelBudgets_PinnedToDocumentedFigures(t *testing.T) {
	want := map[int]time.Duration{
		1: time.Minute, 2: 150 * time.Second, 3: 15 * time.Minute, 4: 45 * time.Minute,
	}
	for lvl, d := range want {
		if got := levelBudget(lvl); got != d {
			t.Errorf("levelBudget(%d) = %s, want %s", lvl, got, d)
		}
	}
}

func TestResolveLevel_Invalid(t *testing.T) {
	for _, in := range []string{"0", "5", "-1", "extreme", "3.5", "one"} {
		if _, _, err := resolveLevel(in, time.Hour); err == nil {
			t.Errorf("resolveLevel(%q) accepted an invalid level", in)
		}
	}
}

// The derived level must fit inside the time the test was given, with the whole
// budget to spare. A level that overruns is killed at the pod deadline, which
// reports Error — no verdict, and a burn-in slot spent for nothing.
func TestDeriveLevel_ChoosesTheDeepestLevelThatFits(t *testing.T) {
	cases := []struct {
		duration time.Duration
		want     int
	}{
		{0, 1},
		{30 * time.Second, 1},
		{59 * time.Second, 1},
		{time.Minute, 1},
		{2 * time.Minute, 1},
		{149 * time.Second, 1},
		{150 * time.Second, 2},
		{10 * time.Minute, 2},
		{15 * time.Minute, 3},
		{44 * time.Minute, 3},
		{45 * time.Minute, 4},
		{6 * time.Hour, 4},
	}
	for _, tc := range cases {
		if got := deriveLevel(tc.duration); got != tc.want {
			t.Errorf("deriveLevel(%s) = %d, want %d", tc.duration, got, tc.want)
		}
	}
}

func TestDeriveLevel_NeverExceedsItsBudget(t *testing.T) {
	for _, d := range []time.Duration{0, time.Second, 90 * time.Second, 14 * time.Minute, 90 * time.Minute} {
		lvl := deriveLevel(d)
		if lvl > 1 && levelBudgets[lvl] > d {
			t.Errorf("deriveLevel(%s) = %d, whose budget %s does not fit", d, lvl, levelBudgets[lvl])
		}
	}
}

// The documented runtimes grow with device count, so the budget does too: the
// 4-GPU basis up to 4 devices, the 8-GPU figures up to 8, and per started group
// of 8 beyond that.
func TestLevelBudgetFor_ScalesWithGPUCount(t *testing.T) {
	cases := []struct {
		level, gpus int
		want        time.Duration
	}{
		{2, 0, 150 * time.Second}, {2, 1, 150 * time.Second}, {2, 4, 150 * time.Second},
		{2, 5, 630 * time.Second}, {2, 8, 630 * time.Second},
		{3, 4, 15 * time.Minute}, {3, 8, 35 * time.Minute},
		{4, 8, 135 * time.Minute}, {4, 16, 270 * time.Minute}, {4, 9, 270 * time.Minute},
		{1, 8, time.Minute}, {1, 16, 2 * time.Minute},
	}
	for _, tc := range cases {
		if got := levelBudgetFor(tc.level, tc.gpus); got != tc.want {
			t.Errorf("levelBudgetFor(%d, %d) = %s, want %s", tc.level, tc.gpus, got, tc.want)
		}
	}
}

// A duration that fits level 2 on 4 GPUs is refused on 8, and a level derived
// from the same duration drops with the device count rather than overrunning.
func TestResolveLevelFor_8GPUNeedsMore(t *testing.T) {
	if _, _, err := resolveLevelFor("2", 5*time.Minute, 4); err != nil {
		t.Errorf("4 GPUs, 5m, level 2 refused: %v", err)
	}
	if _, _, err := resolveLevelFor("2", 5*time.Minute, 8); err == nil {
		t.Error("8 GPUs, 5m, level 2 accepted; the documented 8-GPU figure is under 10.5 min")
	}
	if _, _, err := resolveLevelFor("medium", 11*time.Minute, 8); err != nil {
		t.Errorf("8 GPUs, 11m, level 2 refused: %v", err)
	}
	if got, _, _ := resolveLevelFor("", 20*time.Minute, 4); got != 3 {
		t.Errorf("derived on 4 GPUs from 20m = %d, want 3", got)
	}
	if got, _, _ := resolveLevelFor("", 20*time.Minute, 8); got != 2 {
		t.Errorf("derived on 8 GPUs from 20m = %d, want 2", got)
	}
}
