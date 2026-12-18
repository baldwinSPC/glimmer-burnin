// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ── Allocation budget, at every scope ────────────────────────────────────────
//
// Every scope drives every device it sees — Node scope as one intra-node
// clique, Pair and Group scope as one global rank per visible device — so the
// devices a pod may drive are the ones BURNIN_RESOURCE_LIMITS (plus BURNIN_RESOURCE_CLAIMS) say the pod was
// ALLOCATED. The rule is device_fold.h's parseBudget and planIteration for the
// nvidia.com/ domain — what runners/nccl-rocm and memory-bw apply — and the
// messages are planIteration's, word for word, so the same misconfiguration
// reads the same whichever vendor's image found it:
//
//   - absent (bare metal, where `--gpus all` IS the allocation), or a claim on
//     every GPU of the node: drive every visible device;
//   - budget == visible: drive them all, the intended configuration;
//   - budget < visible: exit 3. A budget is a count, not an identity: on a
//     legacy-runtime host that bakes NVIDIA_VISIBLE_DEVICES=all a pod handed
//     one card sees the whole board, and nothing marks which card is its own,
//     so a collective over the first N would still drive device 0;
//   - budget > visible: exit 3, the allocation is not what the pod asked for;
//   - budget 0 with devices visible: exit 3, the GPU leak, named;
//   - an nvidia.com/ name outside the allow-set, or an entry that is not
//     name=whole-number: exit 3.
//
// A node short of BURNIN_EXPECTED_ACCELERATORS is decided before this, by
// expectedAcceleratorCheck, as planIteration decides it first; and an
// unreadable BURNIN_RESOURCE_CLAIMS is already an Error there. nccl_pair.cu's
// --local-multi-gpu path applies the header itself as well, so the binary
// refuses on its own even when a caller skips this.

type budgetState int

const (
	budgetAbsent budgetState = iota
	budgetEstablished
	budgetAllOfNode
	budgetUnrecognised
	budgetMalformed
)

// budgetEnv is the pod's two allocation variables, as the process sees them.
type budgetEnv struct {
	limits, claims       string
	limitsSet, claimsSet bool
}

func budgetFromEnv() budgetEnv {
	var e budgetEnv
	e.limits, e.limitsSet = os.LookupEnv("BURNIN_RESOURCE_LIMITS")
	e.claims, e.claimsSet = os.LookupEnv(resourceClaimsEnv)
	return e
}

// parseNvidiaLimits is device_fold.h's parseLimits with nvidiaResources():
// nvidia.com/gpu and nvidia.com/mig-* are summed, another nvidia.com/ name is
// Unrecognised, other domains are ignored, and limits naming none of ours are
// an allocation of zero.
func parseNvidiaLimits(raw string, set bool) (state budgetState, count int, detail string) {
	if !set {
		return budgetAbsent, 0, ""
	}
	if raw == "" {
		return budgetMalformed, 0, "(set but empty)"
	}
	for _, item := range strings.Split(raw, ",") {
		if item == "" {
			continue
		}
		name, qty, ok := strings.Cut(item, "=")
		if !ok {
			return budgetMalformed, 0, item
		}
		if !strings.HasPrefix(name, "nvidia.com/") {
			continue
		}
		if name != "nvidia.com/gpu" && !strings.HasPrefix(name, "nvidia.com/mig-") {
			return budgetUnrecognised, 0, name
		}
		n, err := strconv.Atoi(qty)
		if err != nil || n < 0 {
			return budgetMalformed, 0, item
		}
		count += n
	}
	return budgetEstablished, count, ""
}

// parseNvidiaBudget is device_fold.h's parseBudget: the limits, plus counted
// DRA claims (an absent limits budget counts as zero once a claim is counted),
// and a claim on every matching device makes it the whole node.
func parseNvidiaBudget(e budgetEnv) (state budgetState, count int, detail string) {
	state, count, detail = parseNvidiaLimits(e.limits, e.limitsSet)
	if state == budgetUnrecognised || state == budgetMalformed {
		return state, count, detail
	}
	claims, claimed, why := parseResourceClaims(e.claims, e.claimsSet, nvidiaClaimClasses())
	switch claims {
	case claimsUnreadable:
		return budgetMalformed, 0, why
	case claimsAllOfNode:
		return budgetAllOfNode, 0, ""
	case claimsCounted:
		return budgetEstablished, count + claimed, ""
	}
	return state, count, detail
}

// allocationBudget is the Error message for a run, at any scope, whose
// allocation does not let it drive the `visible` devices, or "" when it may
// drive them all. visible is at least one: zero visible keeps the skip each
// scope already answers with before this is asked.
func allocationBudget(visible int, e budgetEnv) string {
	state, budget, detail := parseNvidiaBudget(e)
	switch state {
	case budgetAbsent, budgetAllOfNode:
		return ""
	case budgetUnrecognised:
		return "the pod's allocation (BURNIN_RESOURCE_LIMITS / BURNIN_RESOURCE_CLAIMS) names " + detail +
			", a resource under this runner's vendor domain that it does not know how to count; the allocation cannot be established, so no device is measured"
	case budgetMalformed:
		return "the pod's allocation entry " + detail +
			" is not name=whole-number (or a claim count the operator could not establish, \"?\"); the allocation cannot be established"
	}
	switch {
	case budget == visible:
		return ""
	case budget == 0:
		return fmt.Sprintf("this pod's limits request no accelerator this runner counts, yet the runtime shows %d device(s); "+
			"that is the GPU leak — devices visible that were never allocated — and none of them is measured", visible)
	case budget < visible:
		return fmt.Sprintf("the runtime shows %d device(s) but this pod was allocated %d; a budget is a count, not an identity, "+
			"so which devices are this pod's cannot be established (legacy-runtime host injecting NVIDIA_VISIBLE_DEVICES=all?) "+
			"— no device is measured", visible, budget)
	default:
		return fmt.Sprintf("this pod was allocated %d device(s) but the runtime shows %d; the allocation is not what the pod "+
			"asked for, and a fold over a partial board would certify devices nobody measured", budget, visible)
	}
}
