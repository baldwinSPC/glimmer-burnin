// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// THE FAIL-CLOSED COVERAGE TABLE (#629).
//
// The matrix says how each required FAULT is answered. This table reads it the
// other way, by the rules the judge enforces, and asks of every runner:
//
//   - no device: is the no-device path executed or delegated?
//   - unreadable counter: is an unread counter shown to be omitted?
//   - Error emits no measurand: does at least one executed case end in Error,
//     so the judge checks that no measurand carries a value there?
//   - skip needs a marker: if the runner can skip at all, does an executed
//     case end in Skip with its marker?
//   - n/a only when positive: does an executed Skip or Error case exist for
//     the judge's "nothing looked at, nothing n/a" check, and, for a runner
//     that prints n/a, is an unread counter shown to be omitted rather than
//     declared n/a?
//
// A Go runner must answer all five; the only excuse is a stated gap waiting on
// simulated devices (#771), and only for the first two. A C++/CUDA/HIP runner
// cannot be executed on a CI host as its image builds it, so its Error, Skip
// and n/a columns are gaps until #771 — except where its host build runs
// against the stand-in driver (soakharness_test.go: the CUDA soak family,
// whose MIG Skip, Error and unread-counter cases are executed there).
// Run with -v to print the table.

type coverageCell struct {
	text string
	ok   bool
}

func TestFailClosedCoverageTable(t *testing.T) {
	var table strings.Builder
	table.WriteString("| runner | no device | unreadable counter | Error emits no measurand | skip needs a marker | n/a only when positive |\n")
	table.WriteString("|---|---|---|---|---|---|\n")
	for _, dir := range sortedMatrixKeys() {
		entry := conformanceMatrix[dir]
		isGo := dirHasGoSources(t, dir)
		cells := []coverageCell{
			dispositionCell(entry, caseNoDevice, isGo),
			dispositionCell(entry, caseCounterUnreadable, isGo),
			errorCell(entry, isGo),
			skipCell(t, dir, entry, isGo),
			naCell(t, dir, entry, isGo),
		}
		names := []string{"no device", "unreadable counter", "Error emits no measurand", "skip needs a marker",
			"n/a only when positive"}
		row := []string{dir}
		for i, c := range cells {
			row = append(row, c.text)
			if isGo && !c.ok {
				t.Errorf("runners/%s: %q is not covered (%s)", dir, names[i], c.text)
			}
		}
		table.WriteString("| " + strings.Join(row, " | ") + " |\n")
	}
	t.Logf("fail-closed coverage:\n%s", table.String())
}

// dispositionCell reads one required case off the matrix. A Go runner may
// leave it a gap only while it waits on simulated devices.
func dispositionCell(entry conformance, id caseID, isGo bool) coverageCell {
	n := 0
	for _, c := range entry.exec {
		if c.id == id {
			n++
		}
	}
	switch {
	case n > 0:
		return coverageCell{fmt.Sprintf("executed (%d)", n), true}
	case len(entry.delegated[id]) > 0:
		return coverageCell{"delegated", true}
	case entry.notApplicable[id] != "":
		return coverageCell{"n/a: " + entry.notApplicable[id], true}
	case entry.gaps[id] != "":
		return coverageCell{"gap (#771)", !isGo || strings.Contains(entry.gaps[id], needsDeviceSimulation)}
	}
	return coverageCell{"unaccounted", false}
}

func countWant(entry conformance, v runner.Verdict, needMarker bool) int {
	n := 0
	for _, c := range entry.exec {
		if c.want == v && (!needMarker || c.marker != "") {
			n++
		}
	}
	return n
}

// hostHarnessRan reports whether a C++/CUDA row's host build is executed
// against the stand-in driver (soakharness_test.go): its Error cases are judged
// for measurands, and its unread counters for omission rather than n/a.
func hostHarnessRan(entry conformance) bool {
	for _, refs := range entry.delegated {
		if contains(refs, soakHarnessTest) || contains(refs, hostHarnessTest) {
			return true
		}
	}
	return false
}

func errorCell(entry conformance, isGo bool) coverageCell {
	if !isGo && hostHarnessRan(entry) {
		return coverageCell{"delegated (host build, stand-in driver)", true}
	}
	if !isGo {
		return coverageCell{"gap (#771)", false}
	}
	if len(entry.measurands) == 0 {
		return coverageCell{"no measurands named", false}
	}
	if n := countWant(entry, runner.VerdictError, false); n > 0 {
		return coverageCell{fmt.Sprintf("executed (%d)", n), true}
	}
	return coverageCell{"no executed Error case", false}
}

func skipCell(t *testing.T, dir string, entry conformance, isGo bool) coverageCell {
	if len(printedSkipMarkers(t, dir)) == 0 {
		return coverageCell{"never skips (an unmarked exit 2 is Error)", true}
	}
	if !isGo && hostHarnessRan(entry) {
		return coverageCell{"delegated (host build, stand-in driver)", true}
	}
	if !isGo {
		return coverageCell{"gap (#771)", false}
	}
	if n := countWant(entry, runner.VerdictSkip, true); n > 0 {
		return coverageCell{fmt.Sprintf("executed (%d)", n), true}
	}
	return coverageCell{"can skip, no executed Skip case with its marker", false}
}

func naCell(t *testing.T, dir string, entry conformance, isGo bool) coverageCell {
	if !isGo && hostHarnessRan(entry) {
		return coverageCell{"delegated (host build, stand-in driver); unread vs n/a executed", true}
	}
	if !isGo {
		return coverageCell{"gap (#771)", false}
	}
	judged := countWant(entry, runner.VerdictError, false) + countWant(entry, runner.VerdictSkip, false)
	if judged == 0 || len(entry.measurands) == 0 {
		return coverageCell{"no executed Skip or Error case to judge", false}
	}
	if !printsNA(t, dir) {
		return coverageCell{fmt.Sprintf("judged (%d); prints no n/a", judged), true}
	}
	for _, c := range entry.exec {
		if len(c.absent) > 0 || len(c.unmeasurable) > 0 {
			return coverageCell{fmt.Sprintf("judged (%d); unread vs n/a executed", judged), true}
		}
	}
	if len(entry.delegated[caseCounterUnreadable]) > 0 {
		return coverageCell{fmt.Sprintf("judged (%d); unread vs n/a delegated", judged), true}
	}
	return coverageCell{"prints n/a, and nothing shows an unread counter is not declared n/a", false}
}

// printsNA reports whether a runner's own code (comments removed) can print
// an n/a value.
func printsNA(t *testing.T, dir string) bool {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range strings.Split(string(b), "\n") {
			if strings.Contains(lineComment.ReplaceAllString(l, ""), `"n/a"`) {
				return true
			}
		}
	}
	return false
}
