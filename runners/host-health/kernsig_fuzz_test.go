// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

// FuzzKernelLogSignatures drives a raw /dev/kmsg read through the record
// splitter and the kernel-signature classifier, the path every Xid and amdgpu
// fault takes to the verdict. Whatever the kernel log holds: no panic; the
// unconsumed tail is a partial line; every message handed on is one line; and
// every fatal event is attributed to exactly one device bucket, so the fatal
// counts and the per-device tally always agree.
//
// Run it with: go test ./runners/host-health -run '^$' -fuzz '^FuzzKernelLogSignatures$' -fuzztime 60s
func FuzzKernelLogSignatures(f *testing.F) {
	for _, s := range []string{
		"3,100,200,-;NVRM: Xid (PCI:0000:01:00): 79, pid=1, GPU has fallen off the bus.\n",
		"3,100,200,-;NVRM: Xid: 48, An uncorrectable double bit error\n SUBSYSTEM=pci\n DEVICE=+pci:0000:01:00.0\n",
		"4,1,2,-;nvrm: xid (pci:0000:AB:00.1): 13, pid=1234, Graphics SM Warp Exception\n",
		"3,1,2,-;NVRM: Xid (PCI:0000:01:00): 99999999999999999999999, overflow\n",
		"3,1,2,-;" + fxRingTimeout + "\n",
		"3,1,2,-;" + fxRingSoft + "\n",
		"3,1,2,-;" + fxGPUReset + "\n" + "3,1,3,-;" + fxResetFailed + "\n",
		"3,1,2,-;amdgpu: ring comp_1.0.0 timeout, no device prefix\n",
		"partial record with no newline",
		"\n\n \t\n;\n",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, chunk string) {
		var tally sigTally
		rest := visitKmsgChunk(chunk, func(m string) {
			if strings.Contains(m, "\n") {
				t.Fatalf("message %q spans lines", m)
			}
			tally.classify(m)
		})
		if strings.Contains(rest, "\n") {
			t.Fatalf("unconsumed tail %q holds a complete line", rest)
		}
		if !strings.HasSuffix(chunk, rest) {
			t.Fatalf("unconsumed tail %q is not the end of the chunk", rest)
		}

		var attributed int64
		for dev, classes := range tally.fatalDevice {
			if dev != noDevice && (dev != strings.ToLower(dev) || !strings.Contains(dev, ".")) {
				t.Fatalf("fatal event attributed to unnormalised address %q", dev)
			}
			for class, n := range classes {
				if n <= 0 {
					t.Fatalf("device %q class %q has count %d", dev, class, n)
				}
				attributed += n
			}
		}
		if attributed != tally.xidFatal+tally.amdFatal {
			t.Fatalf("%d fatal events attributed, %d counted (xid %d, amdgpu %d)",
				attributed, tally.xidFatal+tally.amdFatal, tally.xidFatal, tally.amdFatal)
		}
		_ = tally.xidCodesLabel()
		_ = tally.amdClassesLabel()
		_ = tally.fatalDevicesLabel()
	})
}
