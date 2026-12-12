// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"strings"
	"testing"
)

// BURNIN_SOAK_MEMORY_FRACTION asks a soak to cover a share of device memory
// (#649). When the fill cannot be sized — the free-memory query failed, or
// nothing is free past the safety reserve — the NVIDIA engine refuses (Error).
// The ROCm engine warned and soaked without the fill, so a run asked to cover
// memory passed without covering it. Both engines refuse, by name.
func TestMemoryFillThatCannotBeSizedIsRefused(t *testing.T) {
	engines := map[string][]string{
		"thermal-soak/soak_core.cuh": {
			"cudaMemGetInfo failed, so the fill cannot be sized",
			"MiB safety reserve; refusing rather than filling past it",
		},
		"thermal-soak-rocm/soak_core_rocm.h": {
			"hipMemGetInfo failed, so the fill cannot be sized",
			"MiB safety reserve; refusing rather than filling past it",
		},
	}
	for path, want := range engines {
		raw, err := os.ReadFile(path) //nolint:gosec // a fixed path under runners/
		if err != nil {
			t.Fatal(err)
		}
		code := blockComment.ReplaceAllString(lineComment.ReplaceAllString(string(raw), ""), "")
		if !strings.Contains(code, "BURNIN_SOAK_MEMORY_FRACTION") {
			t.Fatalf("%s no longer names BURNIN_SOAK_MEMORY_FRACTION; the scan is not reading the engine it guards", path)
		}
		for _, w := range want {
			if !strings.Contains(code, w) {
				t.Errorf("%s does not refuse a memory fill it cannot size (%q)", path, w)
			}
		}
		if strings.Contains(code, "memory fill skipped") {
			t.Errorf("%s skips the memory fill with a warning instead of refusing", path)
		}
	}
}
