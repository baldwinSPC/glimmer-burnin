// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"fmt"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The step-deadline grace, shared by both dispatchers: the operator adds it to a
// pod's activeDeadlineSeconds and `burnin run` to a container's timeout. They
// must agree, or a runner killed in a cluster would finish on a bare host (or
// the reverse) and the two would report different verdicts for one execution.

// DefaultDeadlineGraceSeconds is the grace when a test does not set
// spec.deadlineGraceSeconds: room for image pull and container start, which are
// not the test's fault and must not eat its budget.
const DefaultDeadlineGraceSeconds int32 = 120

// MaxDeadlineGraceSeconds is the ceiling the CRD validates against. An hour is
// far more than any setup or teardown seen so far; a grace larger than that
// hides a hung runner for longer than it measures most things.
const MaxDeadlineGraceSeconds int32 = 3600

// DeadlineGraceSeconds is the time an execution may run beyond its duration
// before it is killed. Unset means DefaultDeadlineGraceSeconds, so a test that
// does not ask is held to exactly the bound it always was.
//
// A value outside [0, MaxDeadlineGraceSeconds] is refused by the CRD and by
// ValidateDeadlineGrace; it is clamped here as well, because neither dispatcher
// may assume admission ran (`burnin run` reads YAML no apiserver ever saw).
func DeadlineGraceSeconds(spec *api.BurnInTestSpec) int32 {
	if spec == nil || spec.DeadlineGraceSeconds == nil {
		return DefaultDeadlineGraceSeconds
	}
	v := *spec.DeadlineGraceSeconds
	switch {
	case v < 0:
		return DefaultDeadlineGraceSeconds
	case v > MaxDeadlineGraceSeconds:
		return MaxDeadlineGraceSeconds
	}
	return v
}

// ValidateDeadlineGrace refuses a spec.deadlineGraceSeconds outside
// [0, MaxDeadlineGraceSeconds], by the same rule the CRD enforces at admission.
func ValidateDeadlineGrace(name string, spec *api.BurnInTestSpec) error {
	if spec == nil || spec.DeadlineGraceSeconds == nil {
		return nil
	}
	if v := *spec.DeadlineGraceSeconds; v < 0 || v > MaxDeadlineGraceSeconds {
		return fmt.Errorf("test %q sets spec.deadlineGraceSeconds to %d; it must be between 0 and %d",
			name, v, MaxDeadlineGraceSeconds)
	}
	return nil
}
