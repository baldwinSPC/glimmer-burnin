package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// defaultLevel is the level that runs when neither BURNIN_DCGM_LEVEL nor
// BURNIN_DURATION_SECONDS is set: level 1, DCGM's NVML-only deployment check
// (no CUDA plugins). A profile can therefore include dcgm-diag with
// durationSeconds unset as a cheap smoke check; the runner then bounds itself at
// 4 x levelBudgets[1]. Pinned by TestDefaultLevelWhenDurationUnset.
const defaultLevel = 1

// levelBudgets is the wall-clock budget for each DCGM run level
// (`dcgmi diag -r`). Level 1 is the NVML-only deployment check, 2 adds the
// short CUDA-backed tests, 3 the long ones, 4 the extended production suite.
//
// The figures come from NVIDIA's DCGM documentation, taking the larger of the
// two published numbers for a 4-GPU system:
//
//   - dcgmi diag reference
//     (docs.nvidia.com/datacenter/dcgm/latest/reference/command-line-reference/dcgmi/dcgmi-diag.html):
//     level 1 "normally lasting seconds", level 2 "approximately two minutes",
//     level 3 "approximately 15 minutes", level 4 gives no figure.
//   - DCGM Diagnostics user guide
//     (docs.nvidia.com/datacenter/dcgm/latest/user-guide/dcgm-diagnostics.html),
//     measured on Hopper: r1 < 2.5 s; r2 < 2.5 min on 4 GPUs, < 10.5 min on 8;
//     r3 < 10 min on 4 GPUs, < 35 min on 8; r4 < 45 min on 4 GPUs, < 2.25 h on 8.
//
// Level 1 is given a one-minute floor, not 2.5 s, to cover dcgmi start-up and
// the engine connection. These are minimums for a 4-GPU node with the default
// plugin allowlist: an 8-GPU node, or a run that enables gated plugins, needs
// more, so set BURNIN_DURATION_SECONDS explicitly there. They have not been
// re-measured on this project's hardware (#370 is still open for that).
//
// They are used three ways: to derive a level from the time the test was given,
// to reject an explicit level whose duration is below its budget, and to bound
// the diagnostic when no duration was supplied at all. Index 0 is unused so the
// index IS the level.
var levelBudgets = [5]time.Duration{
	1: 1 * time.Minute,
	2: 150 * time.Second,
	3: 15 * time.Minute,
	4: 45 * time.Minute,
}

// namedLevels are the spellings DCGM itself accepts for -r, so an operator who
// knows dcgmi can write what they already know.
var namedLevels = map[string]int{
	"short":  1,
	"quick":  1,
	"medium": 2,
	"long":   3,
	"xlong":  4,
}

// levelBudgets8 is the same table for an 8-GPU system, from the user guide's
// 8-GPU column: r2 < 10.5 min, r3 < 35 min, r4 < 2.25 h. Level 1 is flat up to 8 GPUs.
var levelBudgets8 = [5]time.Duration{
	1: 1 * time.Minute,
	2: 10*time.Minute + 30*time.Second,
	3: 35 * time.Minute,
	4: 135 * time.Minute,
}

// levelBudget is the 4-GPU-basis budget, which is also what an unknown GPU
// count gets.
func levelBudget(level int) time.Duration { return levelBudgetFor(level, 0) }

// levelBudgetFor scales the budget by the number of GPUs DCGM sees: up to 4
// uses the 4-GPU figures, 5-8 the 8-GPU figures, and beyond 8 the 8-GPU figure
// per started group of 8 (the documented runtimes grow with device count, and
// nothing is published past 8). gpus <= 0 means not known yet.
func levelBudgetFor(level, gpus int) time.Duration {
	if level < 1 || level >= len(levelBudgets) {
		level = 1
	}
	switch {
	case gpus <= 4:
		return levelBudgets[level]
	case gpus <= 8:
		return levelBudgets8[level]
	default:
		return levelBudgets8[level] * time.Duration((gpus+7)/8)
	}
}

// resolveLevel decides which DCGM run level to ask for.
//
// An explicit BURNIN_DCGM_LEVEL always wins, and is never downgraded: the
// operator asked for a specific level of scrutiny, and quietly substituting a
// weaker one would turn a level-4 acceptance gate into a level-1 one with
// nothing in the output saying so. When a duration is also set and is shorter
// than the level's budget, the run is refused here, at plan time, rather than
// started and cut off mid-diagnostic. An unset duration (0) is not refused: the
// runner then bounds itself at four times the level's budget.
//
// Otherwise the level is derived from the time the test was given, choosing the
// highest level whose whole budget fits. A level chosen with no headroom would
// be killed at the pod's activeDeadlineSeconds, which reports Error — no
// verdict, and a wasted burn-in slot.
//
// The second return says where the level came from; it is emitted as evidence,
// because "why did this node run a level 1?" is otherwise unanswerable from the
// log alone.
func resolveLevel(explicit string, duration time.Duration) (int, string, error) {
	return resolveLevelFor(explicit, duration, 0)
}

// resolveLevelFor is resolveLevel with the GPU count DCGM discovered, which
// scales the budgets (levelBudgetFor). gpus <= 0 means not known.
func resolveLevelFor(explicit string, duration time.Duration, gpus int) (int, string, error) {
	explicit = strings.ToLower(strings.TrimSpace(explicit))
	if explicit != "" {
		if lvl, ok := namedLevels[explicit]; ok {
			return lvl, "explicit", checkFits(explicit, lvl, duration, gpus)
		}
		lvl, err := strconv.Atoi(explicit)
		if err != nil || lvl < 1 || lvl > 4 {
			return 0, "", fmt.Errorf(
				"BURNIN_DCGM_LEVEL=%q is not a DCGM run level: use 1-4, or short/medium/long/xlong",
				explicit)
		}
		return lvl, "explicit", checkFits(explicit, lvl, duration, gpus)
	}
	return deriveLevelFor(duration, gpus), "derived", nil
}

// checkFits refuses an explicit level whose budget exceeds a duration that was
// actually set. Zero means unset and always fits.
func checkFits(raw string, level int, duration time.Duration, gpus int) error {
	if need := levelBudgetFor(level, gpus); duration > 0 && duration < need {
		return fmt.Errorf(
			"BURNIN_DCGM_LEVEL=%s (level %d) needs at least %s for %s but BURNIN_DURATION_SECONDS is %s: "+
				"raise the duration or lower the level (the level is never downgraded for you)",
			raw, level, need, gpuBasis(gpus), duration)
	}
	return nil
}

// deriveLevel picks the deepest level whose budget fits in the time available.
func deriveLevel(duration time.Duration) int { return deriveLevelFor(duration, 0) }

// gpuBasis names the GPU count a budget was scaled for, for error text.
func gpuBasis(gpus int) string {
	if gpus <= 0 {
		return "a 4-GPU node (GPU count not yet known)"
	}
	return fmt.Sprintf("%d GPU(s)", gpus)
}

func deriveLevelFor(duration time.Duration, gpus int) int {
	for lvl := 4; lvl >= 2; lvl-- {
		if duration >= levelBudgetFor(lvl, gpus) {
			return lvl
		}
	}
	// The default level is the floor rather than "run nothing": the deployment
	// checks are cheap, and a node that is misconfigured (denylisted device,
	// wrong driver, no persistence mode) is worth catching even in a minute. It
	// is also what an unset duration (0) lands on.
	return defaultLevel
}
