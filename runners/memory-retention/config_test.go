// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

// env builds a getenvFunc over a map, mirroring runners/memory-stress's own
// helper: a test never touches the process environment, and cases stay
// independent of each other.
func env(pairs map[string]string) getenvFunc {
	return func(name string) (string, bool) {
		v, ok := pairs[name]
		return v, ok
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := loadConfig(env(nil))
	if err != nil {
		t.Fatalf("loadConfig with an empty environment: %v", err)
	}
	if cfg.durationSeconds != defaultDurationSeconds {
		t.Errorf("durationSeconds = %d, want the default %d", cfg.durationSeconds, defaultDurationSeconds)
	}
	if cfg.regionMB != 0 {
		t.Errorf("regionMB = %d, want 0 (auto-size)", cfg.regionMB)
	}
	if cfg.fraction != defaultFraction {
		t.Errorf("fraction = %v, want the default %v", cfg.fraction, defaultFraction)
	}
}

func TestLoadConfigRejectsGarbage(t *testing.T) {
	cases := map[string]map[string]string{
		"non-integer duration":       {"BURNIN_DURATION_SECONDS": "soon"},
		"non-integer region":         {"BURNIN_RETENTION_MB": "lots"},
		"fraction out of range":      {"BURNIN_RETENTION_FRACTION": "1.5"},
		"negative hold":              {"BURNIN_RETENTION_HOLD_SECONDS": "-5"},
		"region below allowed range": {"BURNIN_RETENTION_MB": "-1"},
	}
	for name, vars := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := loadConfig(env(vars)); err == nil {
				t.Errorf("loadConfig accepted %v", vars)
			}
		})
	}
}

func TestPlanRunAutoSizes(t *testing.T) {
	cfg, err := loadConfig(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 128 * 1024 * mib, memAvailableBytes: 100 * 1024 * mib}
	p, err := planRun(cfg, sys)
	if err != nil {
		t.Fatalf("planRun: %v", err)
	}
	wantMB := int64(float64(100*1024) * defaultFraction)
	if p.regionMB != wantMB {
		t.Errorf("regionMB = %d, want %d (%.0f%% of available)", p.regionMB, wantMB, defaultFraction*100)
	}
	if p.explicitRegion {
		t.Error("explicitRegion = true for an auto-sized plan")
	}
}

func TestPlanRunObeysExplicitRegionEvenAboveTheCgroupLimit(t *testing.T) {
	// The same rule memory-stress's own BURNIN_MEMORY_MB follows: an explicit
	// size is obeyed, not clamped, because clamping would silently test less
	// memory than the profile says it does. The pod either has the room or
	// the kernel OOM-kills it, which is a real, visible signal — not a
	// smaller number quietly substituted for what was asked.
	cfg, err := loadConfig(env(map[string]string{"BURNIN_RETENTION_MB": "99999"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 1024 * mib, memAvailableBytes: 512 * mib, limitBytes: 256 * mib}
	p, err := planRun(cfg, sys)
	if err != nil {
		t.Fatalf("planRun: %v", err)
	}
	if p.regionMB != 99999 || !p.explicitRegion {
		t.Errorf("regionMB = %d (explicit=%v), want 99999 (explicit=true), unclamped", p.regionMB, p.explicitRegion)
	}
}

func TestPlanRunRefusesATooSmallRegionUnderACgroupLimit(t *testing.T) {
	cfg, err := loadConfig(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 8 * 1024 * mib, memAvailableBytes: 100 * mib, limitBytes: 100 * mib}
	_, err = planRun(cfg, sys)
	re, ok := err.(*runnerError)
	if !ok || re.code != exitError {
		t.Fatalf("planRun under a tight cgroup limit = %v, want an Error naming the limit", err)
	}
}

func TestPlanRunSkipsATooSmallMachine(t *testing.T) {
	cfg, err := loadConfig(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	// No cgroup limit at all: the machine itself is just small.
	sys := sysInfo{memTotalBytes: 100 * mib, memAvailableBytes: 100 * mib}
	_, err = planRun(cfg, sys)
	re, ok := err.(*runnerError)
	if !ok || re.code != exitSkip {
		t.Fatalf("planRun on a genuinely small machine = %v, want a Skip", err)
	}
}

func TestPlanRunDerivesHoldFromDuration(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"BURNIN_DURATION_SECONDS": "1000"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 128 * 1024 * mib, memAvailableBytes: 100 * 1024 * mib, cpus: 32}
	p, err := planRun(cfg, sys)
	if err != nil {
		t.Fatalf("planRun: %v", err)
	}
	// reserve = max(minReserveSeconds, min(1000/10, maxReserveSeconds)) = 100
	// (1000-100)/2 patterns = 450 per pattern.
	if p.holdSeconds != 450 {
		t.Errorf("holdSeconds = %d, want 450", p.holdSeconds)
	}
	if p.explicitHold {
		t.Error("explicitHold = true for a duration-derived plan")
	}
}

func TestPlanRunRefusesADurationTooShortForAMeaningfulHold(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"BURNIN_DURATION_SECONDS": "40"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 128 * 1024 * mib, memAvailableBytes: 100 * 1024 * mib}
	_, err = planRun(cfg, sys)
	re, ok := err.(*runnerError)
	if !ok || re.code != exitError {
		t.Fatalf("planRun with too little duration = %v, want an Error, not a silently raised floor "+
			"(raising here risks overrunning the pod deadline the operator computed from the original request)", err)
	}
}

func TestPlanRunRefusesAnExplicitHoldBelowTheFloor(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"BURNIN_RETENTION_HOLD_SECONDS": "5"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 128 * 1024 * mib, memAvailableBytes: 100 * 1024 * mib}
	_, err = planRun(cfg, sys)
	re, ok := err.(*runnerError)
	if !ok || re.code != exitError {
		t.Fatalf("planRun with BURNIN_RETENTION_HOLD_SECONDS=5 = %v, want an Error below the %ds floor", err, minHoldSeconds)
	}
}

func TestPlanRunObeysAnExplicitHoldAtOrAboveTheFloor(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"BURNIN_RETENTION_HOLD_SECONDS": "45"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 128 * 1024 * mib, memAvailableBytes: 100 * 1024 * mib}
	p, err := planRun(cfg, sys)
	if err != nil {
		t.Fatalf("planRun: %v", err)
	}
	if p.holdSeconds != 45 || !p.explicitHold {
		t.Errorf("holdSeconds = %d (explicit=%v), want 45 (explicit=true)", p.holdSeconds, p.explicitHold)
	}
}

// totalSeconds is what a plan costs end to end: allocate/fill/verify plus every
// pattern's hold.
func totalSeconds(p plan) int { return p.reserveSeconds + len(patternBytes)*p.holdSeconds }

// The failure this change exists for: on a 2 TiB host the auto-sized region is
// 1 TiB, and the old reserve (capped at 120s, verified in one byte loop) could
// not cover it, so the hard cap fired.
func TestPlanRunReserveGrowsWithTheRegionOnALargeHost(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"BURNIN_DURATION_SECONDS": "3600"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 2048 * 1024 * mib, memAvailableBytes: 2000 * 1024 * mib, cpus: 128}
	p, err := planRun(cfg, sys)
	if err != nil {
		t.Fatalf("planRun on a 2 TiB host: %v", err)
	}
	if p.reserveSeconds <= maxReserveSeconds {
		t.Errorf("reserveSeconds = %d, want more than the old %ds cap for a ~1 TiB region", p.reserveSeconds, maxReserveSeconds)
	}
	if p.shrunk {
		t.Error("a 1 hour run on this host fits the whole region; it must not be shrunk")
	}
	if got := totalSeconds(p); got > cfg.durationSeconds {
		t.Errorf("plan needs %ds, more than the %ds duration — the hard cap would fire", got, cfg.durationSeconds)
	}
	if want := int64(float64(2000*1024) * defaultFraction); p.regionMB != want {
		t.Errorf("regionMB = %d, want %d", p.regionMB, want)
	}
}

func TestPlanRunShrinksTheAutoSizedRegionToFitTheDuration(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{"BURNIN_DURATION_SECONDS": "600"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 8192 * 1024 * mib, memAvailableBytes: 8000 * 1024 * mib, cpus: 64}
	p, err := planRun(cfg, sys)
	if err != nil {
		t.Fatalf("planRun: %v", err)
	}
	if !p.shrunk {
		t.Fatal("a 4 TiB region cannot be filled and verified in 600s; it must be shrunk")
	}
	if full := int64(float64(8000*1024) * defaultFraction); p.regionMB >= full {
		t.Errorf("regionMB = %d, want less than the unshrunk %d", p.regionMB, full)
	}
	if got := totalSeconds(p); got > cfg.durationSeconds {
		t.Errorf("shrunk plan still needs %ds of a %ds duration", got, cfg.durationSeconds)
	}
	if p.holdSeconds < minHoldSeconds {
		t.Errorf("holdSeconds = %d, below the %ds floor", p.holdSeconds, minHoldSeconds)
	}
}

func TestPlanRunErrorsWhenNoMinimumRegionFitsTheDuration(t *testing.T) {
	// One worker and a 70 s duration leave 10 s of work time: well under 256 MiB
	// at the modelled rate, so the node cannot be judged rather than skipped.
	cfg, err := loadConfig(env(map[string]string{"BURNIN_DURATION_SECONDS": "75", "BURNIN_RETENTION_MIN_MB": "100000"}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 4096 * 1024 * mib, memAvailableBytes: 4000 * 1024 * mib, cpus: 1}
	_, err = planRun(cfg, sys)
	re, ok := err.(*runnerError)
	if !ok || re.code != exitError || !strings.Contains(re.msg, "not judged") {
		t.Fatalf("planRun = %v, want an Error saying the node was not judged", err)
	}
}

func TestPlanRunRefusesAnExplicitRegionTheDurationCannotCover(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"BURNIN_DURATION_SECONDS": "600", "BURNIN_RETENTION_MB": "4194304", // 4 TiB
	}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 8192 * 1024 * mib, memAvailableBytes: 8000 * 1024 * mib, cpus: 64}
	_, err = planRun(cfg, sys)
	re, ok := err.(*runnerError)
	if !ok || re.code != exitError {
		t.Fatalf("planRun = %v, want an Error: an explicit size is obeyed, never silently shrunk", err)
	}
}

func TestPlanRunRefusesAnExplicitHoldThatCannotFinishBeforeTheHardCap(t *testing.T) {
	cfg, err := loadConfig(env(map[string]string{
		"BURNIN_DURATION_SECONDS": "600", "BURNIN_RETENTION_HOLD_SECONDS": "500",
	}))
	if err != nil {
		t.Fatal(err)
	}
	sys := sysInfo{memTotalBytes: 128 * 1024 * mib, memAvailableBytes: 100 * 1024 * mib, cpus: 32}
	_, err = planRun(cfg, sys)
	re, ok := err.(*runnerError)
	if !ok || re.code != exitError || !strings.Contains(re.msg, "cannot finish") {
		t.Fatalf("planRun = %v, want an up-front Error", err)
	}
}
