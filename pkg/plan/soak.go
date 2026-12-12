// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"fmt"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Segmented-soak arithmetic, for the dispatcher that does not own a copy.
//
// internal/controller/soak.go holds the operator's; `burnin run` segments a soak
// when it journals one (so a reboot costs one segment), and the two must cut the
// same soak into the same windows or they fold different evidence.
// internal/controller/soak_parity_test.go holds the two to each other.

// MinSegmentSeconds is the floor spec.soak.segmentSeconds is validated against.
const MinSegmentSeconds int32 = 300

// defaultDurationSeconds matches the operator's default for an unset duration.
const defaultDurationSeconds int32 = 600

// SegmentSeconds is one segment's window, or 0 when the test is not segmented.
func SegmentSeconds(spec *api.BurnInTestSpec) int32 {
	if spec.Soak == nil || spec.Soak.SegmentSeconds <= 0 {
		return 0
	}
	return spec.Soak.SegmentSeconds
}

// SegmentsRequired is how many windows the soak divides into, rounding UP so
// every segment is a full window; 0 when the test is not segmented.
func SegmentsRequired(spec *api.BurnInTestSpec) int32 {
	seg := SegmentSeconds(spec)
	if seg <= 0 {
		return 0
	}
	duration := spec.DurationSeconds
	if duration <= 0 {
		duration = defaultDurationSeconds
	}
	n := duration / seg
	if duration%seg != 0 {
		n++
	}
	if n < 1 {
		n = 1
	}
	return n
}

// ValidateSoak refuses a segmented test that could not mean what it says, by
// the operator's rules (validateSoak): not a burst-only kind, a segment at or
// above the floor and no longer than the soak, a declared duration, and no
// repeatCount above 1.
func ValidateSoak(name string, spec *api.BurnInTestSpec) error {
	s := spec.Soak
	if s == nil {
		return nil
	}
	switch {
	case spec.Kind.BurstOnly():
		return fmt.Errorf("test %q sets spec.soak but kind %q is burst-only: its runner ignores "+
			"BURNIN_DURATION_SECONDS, so segmenting it would repeat one burst and call it a soak", name, spec.Kind)
	case s.SegmentSeconds < MinSegmentSeconds:
		return fmt.Errorf("test %q sets spec.soak.segmentSeconds to %d, below the %d-second floor",
			name, s.SegmentSeconds, MinSegmentSeconds)
	case spec.DurationSeconds <= 0:
		return fmt.Errorf("test %q sets spec.soak but no spec.durationSeconds — a soak that does not say how "+
			"long it soaks cannot be divided into segments", name)
	case s.SegmentSeconds > spec.DurationSeconds:
		return fmt.Errorf("test %q asks for %d-second segments of a %d-second soak", name, s.SegmentSeconds, spec.DurationSeconds)
	case spec.RepeatCount != nil && *spec.RepeatCount > 1:
		return fmt.Errorf("test %q sets both spec.soak and spec.repeatCount %d; express the length as "+
			"spec.durationSeconds and leave repeatCount at 1", name, *spec.RepeatCount)
	}
	return nil
}
