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

func levelBudget(level int) time.Duration {
	if level < 1 || level >= len(levelBudgets) {
		return levelBudgets[1]
	}
	return levelBudgets[level]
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
	explicit = strings.ToLower(strings.TrimSpace(explicit))
	if explicit != "" {
		if lvl, ok := namedLevels[explicit]; ok {
			return lvl, "explicit", checkFits(explicit, lvl, duration)
		}
		lvl, err := strconv.Atoi(explicit)
		if err != nil || lvl < 1 || lvl > 4 {
			return 0, "", fmt.Errorf(
				"BURNIN_DCGM_LEVEL=%q is not a DCGM run level: use 1-4, or short/medium/long/xlong",
				explicit)
		}
		return lvl, "explicit", checkFits(explicit, lvl, duration)
	}
	return deriveLevel(duration), "derived", nil
}

// checkFits refuses an explicit level whose budget exceeds a duration that was
// actually set. Zero means unset and always fits.
func checkFits(raw string, level int, duration time.Duration) error {
	if duration > 0 && duration < levelBudgets[level] {
		return fmt.Errorf(
			"BURNIN_DCGM_LEVEL=%s (level %d) needs at least %s but BURNIN_DURATION_SECONDS is %s: "+
				"raise the duration or lower the level (the level is never downgraded for you)",
			raw, level, levelBudgets[level], duration)
	}
	return nil
}

// deriveLevel picks the deepest level whose budget fits in the time available.
func deriveLevel(duration time.Duration) int {
	for lvl := 4; lvl >= 2; lvl-- {
		if duration >= levelBudgets[lvl] {
			return lvl
		}
	}
	// The default level is the floor rather than "run nothing": the deployment
	// checks are cheap, and a node that is misconfigured (denylisted device,
	// wrong driver, no persistence mode) is worth catching even in a minute. It
	// is also what an unset duration (0) lands on.
	return defaultLevel
}
