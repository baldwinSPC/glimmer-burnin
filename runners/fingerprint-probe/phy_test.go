// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testdata/phy/{before,after,reset} are sysfs trees (sys/ stands for /sys): two
// Ethernet ports and one two-port InfiniBand device. after is before plus a
// burst of errors on eth0 and on mlx5_0/1; reset has counters below before's
// and one InfiniBand counter that does not exist.

func phySnap(t *testing.T, tree string) phySnapshot {
	t.Helper()
	return snapshotPhy(filepath.Join("testdata", "phy", tree, "sys"), linkConfig{})
}

func phyKV(m []kv) map[string]string {
	out := map[string]string{}
	for _, e := range m {
		out[e.key] = e.val
	}
	return out
}

func TestPhyDeltasAreWhatMovedDuringTheWindow(t *testing.T) {
	got := phyKV(phyMetrics(phySnap(t, "before"), phySnap(t, "after"), 30*time.Second))
	expect(t, got, map[string]string{
		"ethRxCrcErrorsDelta": "7", "ethRxErrorsDelta": "10", "ethTxErrorsDelta": "2",
		"fabricLinkSymbolErrorsDelta": "3", "fabricLinkErrorRecoveryDelta": "2", "fabricLinkDownedDelta": "0",
		"fabricLinkRcvErrorsDelta": "0",
		// The deprecated names ride along, equal, on a node with InfiniBand ports.
		"ibSymbolErrorsDelta": "3", "ibLinkErrorRecoveryDelta": "2", "ibLinkDownedDelta": "0",
		"ibPortRcvErrorsDelta": "0",
		// Since-boot totals include both ports and both interfaces.
		"ethRxCrcErrorsTotal": "112", "fabricLinkSymbolErrorsTotal": "33", "ibSymbolErrorsTotal": "33",
		"phyWindowS": "30",
	})
	d := got["phyErrorDetail"]
	if !strings.HasPrefix(d, "eth0 ") || !strings.Contains(d, "mlx5_0/1 symbol_error +3") {
		t.Errorf("phyErrorDetail = %q, want eth0 first and mlx5_0/1 named", d)
	}
}

func TestPhyQuietWindowIsZeroNotMissing(t *testing.T) {
	s := phySnap(t, "before")
	got := phyKV(phyMetrics(s, s, time.Minute))
	expect(t, got, map[string]string{"ethRxCrcErrorsDelta": "0", "fabricLinkSymbolErrorsDelta": "0", "ibSymbolErrorsDelta": "0"})
	if d, ok := got["phyErrorDetail"]; ok {
		t.Errorf("phyErrorDetail = %q on a quiet window", d)
	}
}

func TestPhyWithoutAWindowReportsNoDeltaAndNeverZero(t *testing.T) {
	s := phySnap(t, "after")
	got := phyKV(phyMetrics(s, s, 0))
	for _, k := range []string{"ethRxCrcErrorsDelta", "ethRxErrorsDelta", "fabricLinkSymbolErrorsDelta", "fabricLinkDownedDelta",
		"ibSymbolErrorsDelta", "ibLinkDownedDelta"} {
		if got[k] != notAvailable {
			t.Errorf("%s = %q with no window, want n/a", k, got[k])
		}
	}
	// Totals are facts without a window.
	expect(t, got, map[string]string{"ethRxCrcErrorsTotal": "112", "phyWindowS": "0"})
}

func TestPhyCounterThatWentBackwardsOrIsMissingIsNA(t *testing.T) {
	got := phyKV(phyMetrics(phySnap(t, "after"), phySnap(t, "reset"), time.Minute))
	// Every counter in reset is below after's: a driver reload, not -N errors.
	for _, k := range []string{"ethRxCrcErrorsDelta", "fabricLinkErrorRecoveryDelta", "ibLinkErrorRecoveryDelta"} {
		if got[k] != notAvailable {
			t.Errorf("%s = %q after a counter reset, want n/a", k, got[k])
		}
	}
	// Missing counter in `after`: a partial sum is not the total.
	got = phyKV(phyMetrics(phySnap(t, "before"), phySnap(t, "reset"), time.Minute))
	if got["fabricLinkSymbolErrorsDelta"] != notAvailable || got["fabricLinkSymbolErrorsTotal"] != notAvailable {
		t.Errorf("symbol errors = %q/%q with a counter missing, want n/a", got["fabricLinkSymbolErrorsDelta"], got["fabricLinkSymbolErrorsTotal"])
	}
}

func TestPhyOnAnEmptyTreeIsNA(t *testing.T) {
	s := snapshotPhy(t.TempDir(), linkConfig{})
	got := phyKV(phyMetrics(s, s, time.Minute))
	for k, v := range got {
		if k != "phyWindowS" && v != notAvailable {
			t.Errorf("%s = %q on an unreadable host, want n/a", k, v)
		}
	}
	if got["fabricLinkSymbolErrorsDelta"] != notAvailable {
		t.Errorf("fabricLinkSymbolErrorsDelta = %q on an unreadable host, want n/a", got["fabricLinkSymbolErrorsDelta"])
	}
	assertNoInfiniBandNames(t, got, "an unreadable host")
}

// An Ethernet fabric: with the InfiniBand device left out, the PHY metrics are
// reported under the neutral names only.
func TestPhyOnAnEthernetFabricReportsNeutralNamesOnly(t *testing.T) {
	cfg := linkConfig{exclude: []string{"mlx5_0"}}
	root := filepath.Join("testdata", "phy")
	b := snapshotPhy(filepath.Join(root, "before", "sys"), cfg)
	a := snapshotPhy(filepath.Join(root, "after", "sys"), cfg)
	got := phyKV(phyMetrics(b, a, time.Minute))
	expect(t, got, map[string]string{"ethRxCrcErrorsDelta": "7", "fabricLinkSymbolErrorsDelta": "0", "fabricLinkSymbolErrorsTotal": "0"})
	assertNoInfiniBandNames(t, got, "an Ethernet-fabric node")
}

func TestPhyExcludedPortsAreLeftOut(t *testing.T) {
	cfg := linkConfig{exclude: []string{"eth0"}}
	root := filepath.Join("testdata", "phy")
	b := snapshotPhy(filepath.Join(root, "before", "sys"), cfg)
	a := snapshotPhy(filepath.Join(root, "after", "sys"), cfg)
	if got := phyKV(phyMetrics(b, a, time.Minute))["ethRxCrcErrorsDelta"]; got != "0" {
		t.Errorf("ethRxCrcErrorsDelta = %q with eth0 excluded, want 0", got)
	}
}
