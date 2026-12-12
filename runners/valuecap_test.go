// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// TestEveryValueSanitiserUsesTheContractCap holds one value cap across both
// languages (#748). docs/runner-contract.md states it; the stamped Go runnerlib
// and every C++ sanitiser copy must use exactly that number and the same "..."
// marker, so a value prints identically whichever language printed it. The
// behaviour at the cap is tested on each side: in Go by
// runners/dcgm-diag/contract_test.go, in C++ by device_fold_test.cc,
// amd_ras_test.cc and mem_health_test.cc (all run by TestCxxUnitTests).
func TestEveryValueSanitiserUsesTheContractCap(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "docs", "runner-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`\*\*Value cap: (\d+) bytes\.\*\*`).FindSubmatch(doc)
	if m == nil {
		t.Fatal(`docs/runner-contract.md no longer states "**Value cap: N bytes.**"; the runners' cap needs a home`)
	}
	capBytes, _ := strconv.Atoi(string(m[1]))
	n := strconv.Itoa(capBytes)

	type rule struct{ glob, cap, marker string }
	rules := []rule{
		{"../hack/runnerlib/runnerlib.go.src", `const maxValueBytes = ` + n + `\n`, `const clipMarker = "\.\.\."`},
		{"*/device_fold.h", `constexpr std::size_t kMaxValueBytes = ` + n + `;`, `out \+= "\.\.\.";`},
		{"*/amd_ras.h", `constexpr std::size_t kMaxBytes = ` + n + `;`, `out \+= "\.\.\.";`},
		{"*/mem_health.h", `constexpr std::size_t kMaxBytes = ` + n + `;`, `out \+= "\.\.\.";`},
	}
	for _, r := range rules {
		paths, err := filepath.Glob(r.glob)
		if err != nil {
			t.Fatal(err)
		}
		if len(paths) == 0 {
			t.Errorf("no file matches %s; this check would pass testing nothing", r.glob)
		}
		capRe, markerRe := regexp.MustCompile(r.cap), regexp.MustCompile(r.marker)
		for _, p := range paths {
			src, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if !capRe.Match(src) {
				t.Errorf("%s does not cap values at the contract's %d bytes (want a line matching %q)", p, capBytes, r.cap)
			}
			if !markerRe.Match(src) {
				t.Errorf(`%s does not mark a cut value with the contract's "..."`, p)
			}
		}
	}
}
