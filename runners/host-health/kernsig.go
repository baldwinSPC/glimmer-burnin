// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Kernel-log signature table: what a kernel-log line MEANS, how bad it is, and
// which PCI device it is about.
//
// Before this table the probe knew one thing about an Xid ("it is one") and one
// thing about amdgpu ("it says reset or RAS"). A node-wide count cannot tell an
// application's out-of-bounds access (Xid 13) from a double-bit ECC error
// (Xid 48), and cannot say WHICH GPU of eight is dying. Here every recognised
// line gets a class, a severity and, when the line names one, a PCI address.
//
// Severity is deliberately coarse:
//
//	sevInfo   recorded and counted as a class, never gates (an application fault,
//	          a recovery that succeeded)
//	sevWarn   hardware-adjacent and worth a human's eyes, never gates on its own
//	sevFatal  the hardware or its firmware reported damage or an unrecovered
//	          failure; counted in xidFatalEvents / amdgpuFatalEvents
//
// The table is DATA, and it is not edited here: it lives in pkg/kernsig and is
// copied into zz_kernsig.go by `go run ./hack/kernsigstamp`, which also writes the
// header the soak watches use. A new signature is a new row there plus a fixture
// line in kernsig_test.go quoting the upstream source it was written from. A line that matches no row is not an error: it falls through to the
// older heuristics in kernlog.go, so the table can only add precision.
//
// Sources are cited per row in pkg/kernsig: upstream Linux kernel format strings
// for amdgpu, and the vendor's Xid catalog for the Xid classes.
//
// NOT VERIFIED AGAINST CAPTURED INSTINCT LOGS. The row strings are upstream
// source, not a capture; a driver release can reword one, and a row that stops
// matching reads as a clean node. Capture-backed fixtures are the follow-up.

type sigSeverity int

const (
	sevInfo sigSeverity = iota
	sevWarn
	sevFatal
)

// xidClass is one row of the Xid table (data in zz_kernsig.go).
type xidClass struct {
	class    string
	severity sigSeverity
	source   string
}

// amdgpuSig is one row of the amdgpu table (data in zz_kernsig.go). The first
// matching row wins. requires, when set, is a substring the line must contain
// before the pattern is tried.
type amdgpuSig struct {
	class    string
	severity sigSeverity
	re       *regexp.Regexp
	requires string
	source   string
}

var (
	xidLine      = regexp.MustCompile("(?i)" + xidLinePattern)
	amdgpuDevice = regexp.MustCompile(amdgpuDevicePattern)
)

// normalizePCI gives a PCI address one spelling: lower case, with a function
// number. The Xid line prints domain:bus:device and sysfs prints
// domain:bus:device.function; a missing function means function 0.
func normalizePCI(addr string) string {
	addr = strings.ToLower(addr)
	if !strings.Contains(addr, ".") {
		addr += ".0"
	}
	return addr
}

// sigTally accumulates classified events over one scan.
type sigTally struct {
	xidFatal    int64
	amdFatal    int64
	xidCodes    map[int]int64               // every Xid code seen, fatal or not
	amdClasses  map[string]int64            // every amdgpu class seen
	fatalDevice map[string]map[string]int64 // PCI address -> class -> fatal count
}

func (t *sigTally) bump(device, class string) {
	if t.fatalDevice == nil {
		t.fatalDevice = map[string]map[string]int64{}
	}
	if t.fatalDevice[device] == nil {
		t.fatalDevice[device] = map[string]int64{}
	}
	t.fatalDevice[device][class]++
}

// classify folds one kernel message into the tally.
func (t *sigTally) classify(m string) {
	if sm := xidLine.FindStringSubmatch(m); sm != nil {
		code, err := strconv.Atoi(sm[2])
		if err != nil {
			return
		}
		if t.xidCodes == nil {
			t.xidCodes = map[int]int64{}
		}
		t.xidCodes[code]++
		if row, ok := xidTable[code]; ok && row.severity == sevFatal {
			t.xidFatal++
			dev := noDevice
			if sm[1] != "" {
				dev = normalizePCI(sm[1])
			}
			t.bump(dev, "xid"+sm[2]+":"+row.class)
		}
		return
	}
	for _, s := range amdgpuSigs {
		if s.requires != "" && !strings.Contains(m, s.requires) {
			continue
		}
		if !s.re.MatchString(m) {
			continue
		}
		if t.amdClasses == nil {
			t.amdClasses = map[string]int64{}
		}
		t.amdClasses[s.class]++
		if s.severity == sevFatal {
			t.amdFatal++
			dev := noDevice
			if dm := amdgpuDevice.FindStringSubmatch(m); dm != nil {
				dev = normalizePCI(dm[1])
			}
			t.bump(dev, s.class)
		}
		return
	}
}

// xidCodesLabel renders "48x2,79x1", codes ascending. Empty when none.
func (t sigTally) xidCodesLabel() string {
	codes := make([]int, 0, len(t.xidCodes))
	for c := range t.xidCodes {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, strconv.Itoa(c)+"x"+strconv.FormatInt(t.xidCodes[c], 10))
	}
	return strings.Join(parts, ",")
}

// amdClassesLabel renders "ring_timeoutx2,gpu_resetx1", sorted by class.
func (t sigTally) amdClassesLabel() string {
	return joinCounts(t.amdClasses)
}

// fatalDevicesLabel renders the per-device attribution of fatal events:
// "0000:01:00.0=xid48:ecc_double_bitx1;0000:03:00.0=ring_timeoutx2". Sorted, so
// two runs on one node diff cleanly.
func (t sigTally) fatalDevicesLabel() string {
	devs := make([]string, 0, len(t.fatalDevice))
	for d := range t.fatalDevice {
		devs = append(devs, d)
	}
	sort.Strings(devs)
	parts := make([]string, 0, len(devs))
	for _, d := range devs {
		parts = append(parts, d+"="+joinCounts(t.fatalDevice[d]))
	}
	return strings.Join(parts, ";")
}

func joinCounts(m map[string]int64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"x"+strconv.FormatInt(m[k], 10))
	}
	return strings.Join(parts, ",")
}
