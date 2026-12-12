// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build unix

package main

import (
	"fmt"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
)

// #771: the probe and hostinfo agree, device for device, on a simulated node of
// every supported part — VGA-class GB10 and RTX cards, 3D-controller HGX
// boards, processing-accelerator MI300-series boards, and the NICs beside them
// that must not count — and both still count a device that fell off the bus,
// because the bus still lists it.
func TestTheProbeReadsEverySimulatedPart(t *testing.T) {
	for _, p := range simdevice.Parts {
		for _, faults := range [][]simdevice.Fault{nil, {simdevice.LostDevice}} {
			n, err := simdevice.Build(t.TempDir(), p, faults...)
			if err != nil {
				t.Fatal(err)
			}
			res := scan(n.SysfsRoot())
			if len(res.Devices) != p.GPUs || len(res.Ambiguous) != 0 {
				t.Errorf("%s %v: %d accelerators and %d ambiguous, want %d and 0",
					p.Name, faults, len(res.Devices), len(res.Ambiguous), p.GPUs)
			}
			for _, d := range res.Devices {
				if d.Vendor != p.Vendor() || d.DeviceID != fmt.Sprintf("0x%04x", p.DeviceID) {
					t.Errorf("%s: %s is %s:%s, want %s:0x%04x", p.Name, d.PCIAddress, d.Vendor, d.DeviceID, p.Vendor(), p.DeviceID)
				}
			}
			theirs := hostinfo.Probe(hostinfo.Options{SysfsRoot: n.SysfsRoot()}).Accelerators
			if len(theirs) != len(res.Devices) {
				t.Fatalf("%s %v: hostinfo found %d, the probe %d", p.Name, faults, len(theirs), len(res.Devices))
			}
			for i, m := range res.Devices {
				h := theirs[i]
				if m.PCIAddress != h.PCIAddress || m.Vendor != h.Vendor || m.DeviceID != h.DeviceID ||
					m.Class != h.Class || m.Driver != h.Driver {
					t.Errorf("%s device %d differs:\n  probe:    %+v\n  hostinfo: %+v", p.Name, i, m, h)
				}
			}
		}
	}
}
