// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

// FuzzKernelLogSignatures drives a raw /dev/kmsg read through the shared
// kernel-log matcher (zz_kernsig.go, stamped from internal/kernsigstamp):
// record splitting, record parsing and signature classification, the path
// every Xid and amdgpu fault takes to the verdict. Whatever the kernel log
// holds: no panic; the unconsumed tail is a partial line; every message handed
// on is one line; every fatal GPU event is attributed to exactly one device
// bucket, so the fatal counts and the per-device tally agree; and every
// classified record is either kept as evidence or counted as dropped.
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
		var tally kmwTally
		var classified int64
		rest := kmwVisitChunk(chunk, func(r kmwRecord) {
			if strings.Contains(r.Msg, "\n") {
				t.Fatalf("message %q spans lines", r.Msg)
			}
			if r.Stamped && (r.Level < 0 || r.Level > 7) {
				t.Fatalf("stamped record has syslog level %d", r.Level)
			}
			if _, ok := kmwClassify(r.Msg); ok {
				classified++
			}
			tally.Add(r)
		})
		if strings.Contains(rest, "\n") {
			t.Fatalf("unconsumed tail %q holds a complete line", rest)
		}
		if !strings.HasSuffix(chunk, rest) {
			t.Fatalf("unconsumed tail %q is not the end of the chunk", rest)
		}

		var attributed int64
		for dev, classes := range tally.FatalDevice {
			if dev != kmwNoDevice && (dev != strings.ToLower(dev) || !strings.Contains(dev, ".")) {
				t.Fatalf("fatal event attributed to unnormalised address %q", dev)
			}
			for class, n := range classes {
				if n <= 0 {
					t.Fatalf("device %q class %q has count %d", dev, class, n)
				}
				attributed += n
			}
		}
		if attributed != tally.XidFatal+tally.AMDFatal {
			t.Fatalf("%d fatal events attributed, %d counted (xid %d, amdgpu %d)",
				attributed, tally.XidFatal+tally.AMDFatal, tally.XidFatal, tally.AMDFatal)
		}
		if tally.Counts["fatal"] < attributed {
			t.Fatalf("fatal count %d is below the %d attributed GPU fatals", tally.Counts["fatal"], attributed)
		}
		if int64(len(tally.Events))+tally.EventsDropped != classified {
			t.Fatalf("%d events kept + %d dropped for %d classified records",
				len(tally.Events), tally.EventsDropped, classified)
		}
		_ = tally.XidCodesLabel()
		_ = tally.AMDClassesLabel()
		_ = tally.FatalDevicesLabel()
	})
}
