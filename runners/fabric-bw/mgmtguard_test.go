// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import "testing"

// The host network namespace's inode moved in Linux 6.17 (#237): it is now the
// fixed NET_NS_INIT_INO, 4026531833, and the old 4026531840 is only the first
// dynamic inode — which a pod's namespace could be given. This guard is a copy
// of tcp-baseline's; see that runner's tests for the full table.
func TestNetnsRecognisesBothInitialInodeNumberings(t *testing.T) {
	rows := []struct {
		name, self, pid1, release string
		want                      netnsKind
	}{
		{"old kernel, legacy inode", "net:[4026531840]", "", "6.11.0-1014-nvidia", netnsHost},
		{"new kernel, fixed inode", "net:[4026531833]", "", "7.0.0-1025-nvidia", netnsHost},
		{"new kernel, legacy inode is not evidence", "net:[4026531840]", "", "7.0.0-1025-nvidia", netnsUnknown},
		{"pod with hostPID on a new kernel", "net:[4026532567]", "net:[4026531833]", "7.0.0-1025-nvidia", netnsNotHost},
		{"pod without hostPID", "net:[4026532567]", "net:[4026532567]", "7.0.0-1025-nvidia", netnsUnknown},
	}
	for _, r := range rows {
		if got := netnsFromLinks(r.self, r.pid1, r.release); got != r.want {
			t.Errorf("%s: netnsFromLinks(%q, %q, %q) = %v, want %v",
				r.name, r.self, r.pid1, r.release, got, r.want)
		}
	}
	if got := classifyRoute("wlan0", "wlan0", false,
		netnsFromLinks("net:[4026531833]", "", "7.0.0-1025-nvidia")); got.decision != routeIsManagement {
		t.Errorf("single-NIC host on a 7.0 kernel: decision = %v, want routeIsManagement (Skip)", got.decision)
	}
}
