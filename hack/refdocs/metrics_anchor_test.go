// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import "testing"

// Names differing only in case share GitHub's slug; the later heading gets the
// -1 GitHub gives it, and every name still has an anchor of its own.
func TestMetricAnchorsAreUniqueAndFollowGitHub(t *testing.T) {
	seen := map[string]string{}
	for n, a := range metricAnchors() {
		if prev, ok := seen[a]; ok {
			t.Errorf("metrics %q and %q share the anchor %q", prev, n, a)
		}
		seen[a] = n
	}
	if a, b := metricAnchor("p2pWindowS"), metricAnchor("p2pWindows"); a == b ||
		(a != "p2pwindows" && b != "p2pwindows") || (a != "p2pwindows-1" && b != "p2pwindows-1") {
		t.Errorf("p2pWindowS -> %q, p2pWindows -> %q; want p2pwindows and p2pwindows-1", a, b)
	}
}
