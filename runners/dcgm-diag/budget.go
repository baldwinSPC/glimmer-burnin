// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"strconv"
	"strings"
)

// The pod's device budget: how many NVIDIA accelerators its own limits
// allocated, from BURNIN_RESOURCE_LIMITS ("name=qty,name=qty", the limits
// verbatim). The rules are device_fold.h's parseBudget for the nvidia.com/
// domain, which the C++ runners use: nvidia.com/gpu and nvidia.com/mig-* are
// counted, any other nvidia.com/ name is refused rather than guessed at, and
// limits naming no NVIDIA resource mean the pod was allocated none.
//
// dcgmi diagnoses every GPU the driver exposes, node-wide, so a budget SMALLER
// than what DCGM sees is the expected shape (docs/dev/multi-device.md lists
// dcgm-diag as a node-wide probe). A budget that cannot be read, or one LARGER
// than what DCGM sees, is not: the first leaves the allocation unknown, the
// second means a GPU this pod was given is not among those diagnosed. Either
// is an Error — the node is unjudged, never passed on the survivors.

type budgetState int

const (
	budgetAbsent budgetState = iota
	budgetEstablished
	budgetUnreadable
)

func parseNvidiaBudget(raw string, set bool) (state budgetState, count int, detail string) {
	if !set {
		return budgetAbsent, 0, ""
	}
	// The operator omits the variable when there are no limits; set but empty
	// is an override to nothing, which must not silently disable the check.
	if raw == "" {
		return budgetUnreadable, 0, "it is set but empty"
	}
	for _, item := range strings.Split(raw, ",") {
		if item == "" {
			continue
		}
		name, qty, ok := strings.Cut(item, "=")
		if !ok {
			return budgetUnreadable, 0, fmt.Sprintf("entry %q is not name=whole-number", item)
		}
		if !strings.HasPrefix(name, "nvidia.com/") {
			continue
		}
		if name != "nvidia.com/gpu" && !strings.HasPrefix(name, "nvidia.com/mig-") {
			return budgetUnreadable, 0, fmt.Sprintf("it names %s, an nvidia.com/ resource this runner does not know how to count", name)
		}
		n, err := strconv.Atoi(qty)
		if err != nil || n < 0 {
			return budgetUnreadable, 0, fmt.Sprintf("entry %q is not name=whole-number", item)
		}
		count += n
	}
	return budgetEstablished, count, ""
}

// unreadableBudget is the Error message for a budget that cannot be read, or "".
func unreadableBudget(raw string, set bool) string {
	if state, _, detail := parseNvidiaBudget(raw, set); state == budgetUnreadable {
		return fmt.Sprintf("BURNIN_RESOURCE_LIMITS is unusable (%s); the pod's GPU allocation cannot be "+
			"established, so the node is unjudged", detail)
	}
	return ""
}

// budgetShortfall is the Error message for a pod allocated more GPUs than DCGM
// sees, or "". gpus is DCGM's count, -1 when it could not be read: with GPUs
// allocated, an unknown count cannot show every one of them was diagnosed.
func budgetShortfall(raw string, set bool, gpus int) string {
	state, budget, _ := parseNvidiaBudget(raw, set)
	if state != budgetEstablished || budget == 0 {
		return ""
	}
	if gpus < 0 {
		return fmt.Sprintf("this pod was allocated %d NVIDIA GPU(s) but DCGM's GPU count could not be read, "+
			"so whether every one of them would be diagnosed cannot be established; the node is unjudged", budget)
	}
	if budget > gpus {
		return fmt.Sprintf("this pod was allocated %d NVIDIA GPU(s) but DCGM sees %d; a GPU the pod was "+
			"given is not among those DCGM would diagnose, so the node is unjudged rather than passed on "+
			"the rest", budget, gpus)
	}
	return ""
}
