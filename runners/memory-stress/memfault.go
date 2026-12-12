// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"strings"
)

// Corroborating a memory fault with a machine check.
//
// THIS FILE IS SHARED, byte for byte, by memory-stress and memory-retention
// (runners/sharedsource_test.go holds the copies together), so the two runners
// turn the same evidence into the same verdict.
//
// On an ECC host an UNCORRECTED memory error usually ends a process rather
// than handing it a wrong value: the machine check poisons the page and the
// kernel's memory-failure handler sends SIGBUS to whoever touches it. The
// process dies before it can compare anything, so its own result says nothing.
// The hardware's report of the error is the evidence, and the fault is its
// effect. A SIGBUS alone is not: a bus error has other causes (a truncated
// mapping, a hugepage pool running dry).

// faultFirstLineMax bounds the kernel-log line quoted in a verdict.
const faultFirstLineMax = 160

// corroborateMemoryFault decides whether a fault (stressapptest killed by
// SIGBUS, memory-retention faulting on its own region) was a hardware memory
// error, and names the part.
//
// Two sources count, and either is enough: an UNCORRECTED machine-check line in
// the kernel log during the window (pkg/kernsig MachineChecks, through
// zz_kernsig.go: an x86 bank record with UC set or a #MC exception, a GHES
// record of recoverable or fatal severity, an EDAC UE line, a memory_failure
// line), or growth in the memory controllers' EDAC uncorrected counters. The
// DIMM or channel comes from the kernel log's location lines (pkg/kernsig
// MemoryLocations) and from the EDAC slots whose uncorrected count grew.
//
// When neither corroborates, the reason says what was looked at, so "no
// machine check was logged" and "the kernel log could not be read" read
// differently; both stay unjudged. kmsgWhy is kmwMemoryEvidence's reason, ""
// when the window was read completely.
func corroborateMemoryFault(fault string, edac edacReport, kmsg kmwMemoryErrors, kmsgWhy string) (bool, string) {
	var evidence []string
	if kmsg.Uncorrected > 0 {
		first := kmsg.First
		if len(first) > faultFirstLineMax {
			first = first[:faultFirstLineMax] + "..."
		}
		evidence = append(evidence, fmt.Sprintf("the kernel logged %d uncorrected machine-check line(s), the first %q",
			kmsg.Uncorrected, first))
	}
	if edac.measured && edac.ue > 0 {
		evidence = append(evidence, fmt.Sprintf("the memory controllers counted %d uncorrected error(s)", edac.ue))
	}
	if len(evidence) > 0 {
		where := make([]string, 0, len(kmsg.Locations)+len(edac.ueSlots))
		where = append(where, kmsg.Locations...)
		where = append(where, edac.ueSlots...)
		at := "no kernel-log line or EDAC slot named the DIMM or channel"
		if len(where) > 0 {
			at = "attributed to " + strings.Join(where, "; ")
		}
		return true, fault + " and " + strings.Join(evidence, " and ") +
			" during the run — an uncorrectable memory error; " + at
	}

	why := "no uncorrected machine-check line was logged during the run"
	if kmsgWhy != "" {
		why = "no machine-check line could be checked (" + kmsgWhy + ")"
	}
	if edac.measured {
		why += " and the memory controllers counted no uncorrected error"
	} else {
		why += " and this node's EDAC counters could not be compared"
	}
	return false, fault + ", but " + why + " — not corroborated as a memory error, so this node's memory was not judged"
}
