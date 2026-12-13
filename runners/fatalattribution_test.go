// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"regexp"
	"strings"
	"testing"
)

// conditionalBusPush is a device's bus ID added to the kernel-log attribution
// list only when it could be read.
var conditionalBusPush = regexp.MustCompile(`(?m)^\s*if \([^\n]*\)\s*busIds\.push_back\(`)

// A runner attributes fatal kernel-log lines (Xid, AER) to the devices it is
// exercising by PCI bus ID: a line on one of them is a Fail, a line elsewhere is
// recorded and never a verdict. A device whose bus ID could not be read is
// missing from that list, so a fatal line on IT was counted as "elsewhere" and
// the device under test passed. p2p-link-soak already treated a partial list as
// unknown and counted every fatal line; pcie-link-soak and pcie-link-soak-rocm
// dropped only the unreadable device. A runner that adds bus IDs conditionally
// must clear the list when any is missing.
func TestUnreadableBusIDCountsEveryFatalLine(t *testing.T) {
	guarded := 0
	for _, dir := range runnerDirs(t) {
		code := runnerSource(t, dir)
		if !conditionalBusPush.MatchString(code) {
			continue
		}
		guarded++
		if !strings.Contains(code, "busIds.clear()") {
			t.Errorf("%s adds a device's bus ID only when it was read, but never clears the list when one is "+
				"missing, so a fatal kernel-log line on that device is not a verdict", dir)
		}
	}
	// Asserted, so a rename that hides the pattern fails instead of passing.
	if guarded < 2 {
		t.Fatalf("found %d runners building a conditional bus-ID list, want at least 2 (pcie-link-soak, -rocm)", guarded)
	}
}
