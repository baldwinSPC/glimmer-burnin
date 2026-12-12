// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"sync"
	"time"
)

// reportPhyAndCabling is the one call main.go makes for #725 and #727. The PHY
// counters are read, the window waited, and the counters read again, while the
// LLDP listener runs alongside; the run takes as long as the longer of the two.
func reportPhyAndCabling(sysfs string) {
	cfg := loadLinkConfig()
	window := loadPhyWindow()

	var cabling []kv
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); cabling = reportCabling() }()

	before := snapshotPhy(sysfs, cfg)
	fecBefore := snapshotFEC(sysfs, before.ethPorts, realEthtool)
	start := time.Now()
	if window > 0 {
		time.Sleep(window)
	}
	after := snapshotPhy(sysfs, cfg)
	fecAfter := snapshotFEC(sysfs, after.ethPorts, realEthtool)
	waited := time.Duration(0)
	if window > 0 {
		waited = time.Since(start).Round(time.Second)
	}
	for _, m := range phyMetrics(before, after, waited) {
		metric(m.key, m.val)
	}
	for _, m := range fecMetrics(fecBefore, fecAfter, waited) {
		metric(m.key, m.val)
	}
	for _, m := range opticMetrics(snapshotOptics(after.ethPorts, realEthtool)) {
		metric(m.key, m.val)
	}
	wg.Wait()
	for _, m := range cabling {
		metric(m.key, m.val)
	}
}
