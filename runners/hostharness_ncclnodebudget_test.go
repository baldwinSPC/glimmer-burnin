// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"strconv"
	"strings"
	"testing"
)

// nccl_pair's Node scope drives what the pod was ALLOCATED (#406, item 4), by
// device_fold.h's planIteration — the rule nccl-rocm applies. On a
// legacy-runtime host a pod handed one card of eight sees all eight; a budget is
// a count, not an identity, so the binary refuses (exit 3) rather than forming
// an eight-rank collective over cards that may be other pods'. The wrapper
// refuses first (runners/nccl/nodebudget.go); this holds the binary to the same
// rule on its own.
func TestNcclPairNodeScopeHoldsToTheAllocation(t *testing.T) {
	bin := buildNcclPair(t)
	for _, tc := range []struct {
		name    string
		devices int
		env     []string
		code    int
		want    string // a fragment of stderr; "" for a run
	}{
		{"one allocated, eight visible", 8, []string{"BURNIN_RESOURCE_LIMITS=nvidia.com/gpu=1"}, 3,
			"the runtime shows 8 device(s) but this pod was allocated 1; a budget is a count, not an identity"},
		{"four allocated, two visible", 2, []string{"BURNIN_RESOURCE_LIMITS=nvidia.com/gpu=4"}, 3,
			"this pod was allocated 4 device(s) but the runtime shows 2"},
		{"no NVIDIA resource allocated, two visible", 2, []string{"BURNIN_RESOURCE_LIMITS=cpu=4"}, 3, "that is the GPU leak"},
		{"an nvidia.com/ resource it cannot count", 2, []string{"BURNIN_RESOURCE_LIMITS=nvidia.com/gpumem=8192"}, 3,
			"names nvidia.com/gpumem"},
		{"the node carries eight and the pod should reach eight", 2,
			[]string{"BURNIN_RESOURCE_LIMITS=nvidia.com/gpu=8", "BURNIN_EXPECTED_ACCELERATORS=8"}, 1, "ExpectedHardwareAbsent"},
		{"allocated the whole board", 8, []string{"BURNIN_RESOURCE_LIMITS=nvidia.com/gpu=8"}, 0, ""},
		{"absent: bare metal drives every visible device", 8, nil, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := <-startPair(t, bin, tc.devices, tc.env, "--local-multi-gpu", "--warmup", "1", "--iters", "1",
				"--sizes", "4096")
			if tc.want == "" {
				// The stand-in NCCL moves no data, so a run that formed the
				// clique and read back is exit 0 with miscompares counted; the
				// point here is that it formed over every device.
				if !strings.Contains(r.stdout, "RESULT_CLIQUE ranks="+strconv.Itoa(tc.devices)+" local="+strconv.Itoa(tc.devices)) {
					t.Fatalf("exit %d, no %d-device clique:\n%s\n%s", r.code, tc.devices, r.stdout, r.stderr)
				}
				return
			}
			if r.code != tc.code || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("exit %d, want %d with %q on stderr:\n%s\n%s", r.code, tc.code, tc.want, r.stdout, r.stderr)
			}
			if strings.Contains(r.stdout, "RESULT_CLIQUE") {
				t.Errorf("a refused run formed a clique:\n%s", r.stdout)
			}
		})
	}
}
