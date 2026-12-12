// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"regexp"
	"strings"
	"testing"
)

// A device whose rated clock cannot be read is unjudged: Error, not Skip
// (#969). A Skip needs positive evidence that the test does not apply to the
// part (docs/runner-contract.md); an unreadable denominator is missing
// evidence, and a Skip there would let a node nobody measured pass.
//
// Each case names the guard that detects the missing rated clock and requires
// that the per-device outcome it sets next is kExitError.
func TestClockprobeMissingRatedClockIsError(t *testing.T) {
	nextOutcome := regexp.MustCompile(`exitCode\s*=\s*(\w+)`)
	cases := []struct {
		dir, guard string
	}{
		// NVML could not report the SM boost clock.
		{"clockprobe", "if (rc != nvmlrt::kSuccess || ratedBoostMHz == 0)"},
		// The pp_dpm_sclk ladder could not be read or parsed.
		{"clockprobe-rocm", "if (!ladderText || !sysfsclocks::ParseDpmSclk("},
		// The ladder parsed but has no positive top level.
		{"clockprobe-rocm", "if (ratedMHz <= 0)"},
		// #301: the rated MEMORY clock, under the same rule. NVML's
		// NOT_SUPPORTED is the one declared exception (checked below).
		{"clockprobe", "deviceGetMaxClockInfo(nvdev, nvmlrt::kClockMem, &ratedMemMHz);"},
		// pp_dpm_mclk present but unreadable, unparseable or with no level.
		{"clockprobe-rocm", "if (mclk.state == sysfsclocks::MclkRating::Unreadable)"},
	}
	for _, c := range cases {
		t.Run(c.dir+"/"+c.guard, func(t *testing.T) {
			code := runnerSource(t, c.dir)
			i := strings.Index(code, c.guard)
			if i < 0 {
				t.Fatalf("guard %q not found in runners/%s; update this test with the code", c.guard, c.dir)
			}
			m := nextOutcome.FindStringSubmatch(code[i:])
			if m == nil {
				t.Fatalf("no exitCode assignment after %q in runners/%s", c.guard, c.dir)
			}
			if m[1] != "kExitError" {
				t.Errorf("runners/%s sets %s when the rated clock is missing, want kExitError: "+
					"the part is unjudged, and nothing shows the test does not apply to it", c.dir, m[1])
			}
		})
	}
}

// memClockPct is a gateable floor (#301), so each clockprobe runner must fold
// it across devices as a minimum (a gate judges the worst device, not device
// 0) and must be able to DECLARE it n/a where the part positively has no
// memory clock to rate. NVIDIA's only such evidence is NOT_SUPPORTED, and that
// branch must not end the device: n/a is a declaration, not an outcome.
func TestClockprobeMemClockPctIsFoldedAndDeclarable(t *testing.T) {
	for _, dir := range []string{"clockprobe", "clockprobe-rocm"} {
		t.Run(dir, func(t *testing.T) {
			code := runnerSource(t, dir)
			if !regexp.MustCompile(`\{"mem_clock_pct",\s*devices::Fold::Min\}`).MatchString(code) {
				t.Errorf("runners/%s does not fold mem_clock_pct as Min across devices; a gate on memClockPct would judge one device", dir)
			}
			if !strings.Contains(code, `"mem_clock_pct=n/a\n"`) || !strings.Contains(code, `"rated_mem_clock_mhz=n/a\n"`) {
				t.Errorf("runners/%s cannot declare memClockPct/ratedMemClockMHz n/a; a RequiredIfMeasurable gate would fail every part with no memory clock", dir)
			}
		})
	}

	code := runnerSource(t, "clockprobe")
	const ns = "} else if (memRc == nvmlrt::kErrorNotSupported) {"
	i := strings.Index(code, ns)
	if i < 0 {
		t.Fatalf("NOT_SUPPORTED branch %q not found in runners/clockprobe; update this test with the code", ns)
	}
	branch := code[i+len(ns):]
	if j := strings.Index(branch, "} else {"); j >= 0 {
		branch = branch[:j]
	}
	if strings.Contains(branch, "exitCode") {
		t.Errorf("runners/clockprobe sets an outcome when NVML says the part has no memory clock; that is an n/a declaration, not an Error or Skip")
	}
}
