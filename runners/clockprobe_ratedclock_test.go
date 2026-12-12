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
