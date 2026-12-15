// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// THE RUNNER CONFORMANCE SUITE (#629).
//
// Fail-closed rules used to live in comments and in each runner's own tests,
// and several runners drifted from them without anything noticing. This file
// makes the rules a MATRIX: every runner directory must say, for every
// required fault, how its fail-closed behaviour is proven —
//
//   - EXECUTED here: the runner's real binary is built and run with injected
//     fakes (a PATH holding only fake tools, a fake sysfs or kernel log, a
//     signal sent mid-window), and its exit code, marker and metric set are
//     checked against the contract (conformance_exec_test.go);
//   - DELEGATED to a named test that already drives that decision with a fake,
//     which this file verifies still exists;
//   - NOT APPLICABLE, with the reason; or
//   - a GAP, with the reason — allowed only for a path real hardware alone can
//     reach. Every C++/CUDA/HIP runner's entry logic is built for the host and
//     driven through its faults by hostharness_test.go, so a fault a stand-in
//     driver, a fixture tree or a fake tool can stage is never a gap.
//
// A runner directory with no entry fails, and so does an entry that leaves a
// required case unaccounted for. That is the "done when" of #629: adding a
// runner without adding it to the suite fails CI.

// caseID is one of the faults every runner must answer for.
type caseID string

const (
	caseNoDevice          caseID = "no device"
	caseFewerDevices      caseID = "fewer devices than budget"
	caseTelemetryMissing  caseID = "telemetry source missing"
	caseCounterUnreadable caseID = "counter unreadable"
	caseToolNotFound      caseID = "tool not found"
	caseFaultMidWindow    caseID = "kernel fault mid-window"
	caseTruncatedOutput   caseID = "truncated output"
	caseTimeout           caseID = "timeout"
	caseSIGTERM           caseID = "SIGTERM mid-window"
)

var requiredCases = []caseID{
	caseNoDevice, caseFewerDevices, caseTelemetryMissing, caseCounterUnreadable,
	caseToolNotFound, caseFaultMidWindow, caseTruncatedOutput, caseTimeout, caseSIGTERM,
}

// caseUnusableRequest is not one of the required faults: it is a pod asked for
// something the runner cannot do (a Group rendezvous handed to a Pair-only
// image, a rendezvous it cannot parse). It is executed where it is the only
// Error path a host without the hardware can reach, so that runner's Error
// output is judged at all. The answer is always an Error, never a Skip (#118).
const caseUnusableRequest caseID = "unusable request"

// casePerDeviceReference is not a fault either: it is the soak family's
// per-device reference digest (#763), each device's own digest printed beside
// the node's and in its per-device.json row, so a device that starts computing
// a different answer can be named. Executed on the host harness for every soak
// that prints a reference digest (hostharness_soakreference_test.go).
const casePerDeviceReference caseID = "per-device reference digest"

// optionalCases may be executed or delegated but need not be accounted for.
var optionalCases = []caseID{caseUnusableRequest, casePerDeviceReference}

// notOnTheHostHarness is the gap a C++ row starts with (cxxRow) until the
// host harness runs the case; TestFailClosedCoverageTable fails while any is
// left.
const notOnTheHostHarness = "not yet run on the host harness (hostharness_test.go)"

// conformance is one runner's row of the matrix.
type conformance struct {
	// measurands are the keys (as the runner PRINTS them) that only a real
	// measurement may carry. On a Skip or Error outcome none of them may hold
	// a value: "could not look" is an omission or n/a, never a number.
	measurands []string

	// exec are the black-box cases run against the real binary. Go runners
	// only: a C++/CUDA/HIP runner cannot be built on a CI host.
	exec []execCase

	// delegated names tests elsewhere that cover a case, as
	// "<path relative to runners/>[:<symbol>]". The file must exist and
	// contain the symbol; a cross-runner reference must test a source file the
	// runner holds a byte-identical copy of, or it proves nothing about it.
	delegated map[caseID][]string

	notApplicable map[caseID]string
	gaps          map[caseID]string
}

func TestEveryRunnerIsInTheConformanceMatrix(t *testing.T) {
	dirs := runnerDirs(t)
	seen := map[string]bool{}
	for _, dir := range dirs {
		seen[dir] = true
		entry, ok := conformanceMatrix[dir]
		if !ok {
			t.Errorf("runners/%s has no row in the conformance matrix (runners/conformance_matrix_test.go). "+
				"Every runner must say, for each required fault, how its fail-closed behaviour is proven — "+
				"executed, delegated to a named test, not applicable, or a stated gap", dir)
			continue
		}
		isGo := dirHasGoSources(t, dir)
		if isGo && len(entry.exec) == 0 {
			t.Errorf("runners/%s is a Go runner but its row executes nothing; a Go runner's entry logic can "+
				"always be run on a CI host, so at least one case must exercise the real binary", dir)
		}
		if !isGo && len(entry.exec) > 0 {
			t.Errorf("runners/%s is not a Go runner but its row declares black-box cases; those need a "+
				"build no CI host can do", dir)
		}
	}
	for dir := range conformanceMatrix {
		if !seen[dir] {
			t.Errorf("the conformance matrix has a row for runners/%s, which does not exist", dir)
		}
	}
}

func TestEveryRequiredCaseIsAccountedFor(t *testing.T) {
	for _, dir := range sortedMatrixKeys() {
		entry := conformanceMatrix[dir]
		executed := map[caseID]bool{}
		for _, c := range entry.exec {
			executed[c.id] = true
		}
		required := map[caseID]bool{}
		for _, id := range requiredCases {
			required[id] = true
			var how []string
			if executed[id] {
				how = append(how, "executed")
			}
			if len(entry.delegated[id]) > 0 {
				how = append(how, "delegated")
			}
			if r, ok := entry.notApplicable[id]; ok {
				how = append(how, "not applicable")
				if strings.TrimSpace(r) == "" {
					t.Errorf("runners/%s: %q is declared not applicable without a reason", dir, id)
				}
			}
			if r, ok := entry.gaps[id]; ok {
				how = append(how, "gap")
				if strings.TrimSpace(r) == "" {
					t.Errorf("runners/%s: %q is declared a gap without a reason", dir, id)
				}
			}
			switch {
			case len(how) == 0:
				t.Errorf("runners/%s does not account for %q: execute it, delegate it to a named test, "+
					"or declare it not applicable or a gap — with the reason", dir, id)
			case len(how) > 1 && (contains(how, "not applicable") || contains(how, "gap")):
				t.Errorf("runners/%s: %q is both covered and excused (%s); pick one", dir, id, strings.Join(how, ", "))
			}
		}
		// An optional case may be covered, never excused.
		covered := map[caseID]bool{}
		for id := range required {
			covered[id] = true
		}
		for _, id := range optionalCases {
			covered[id] = true
		}
		for id := range entry.delegated {
			if !covered[id] {
				t.Errorf("runners/%s: unknown case %q", dir, id)
			}
		}
		for _, m := range []map[caseID]string{entry.notApplicable, entry.gaps} {
			for id := range m {
				if !required[id] {
					t.Errorf("runners/%s: unknown case %q", dir, id)
				}
			}
		}
		for _, c := range entry.exec {
			if !covered[c.id] {
				t.Errorf("runners/%s: exec case %q has unknown case id %q", dir, c.name, c.id)
			}
		}
	}
}

// TestDelegatedConformanceTestsExist keeps the delegations honest: a renamed
// or deleted test would otherwise leave the matrix claiming coverage that
// nothing provides.
func TestDelegatedConformanceTestsExist(t *testing.T) {
	for _, dir := range sortedMatrixKeys() {
		for id, refs := range conformanceMatrix[dir].delegated {
			for _, ref := range refs {
				if err := checkDelegation(t, dir, ref); err != nil {
					t.Errorf("runners/%s %q → %s: %v", dir, id, ref, err)
				}
			}
		}
	}
}

// TestConformanceKeysAreKeysTheRunnerPrints stops an assertion going vacuous.
// "tests_failed must carry no value" passes forever if the runner renames the
// key, so every key the matrix names must still be a string literal in the
// runner's own sources.
func TestConformanceKeysAreKeysTheRunnerPrints(t *testing.T) {
	for _, dir := range sortedMatrixKeys() {
		entry := conformanceMatrix[dir]
		keys := append([]string{}, entry.measurands...)
		for _, c := range entry.exec {
			keys = append(keys, c.absent...)
			keys = append(keys, c.unmeasurable...)
			for k := range c.values {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			continue
		}
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !dirHasGoSources(t, dir) {
			// A C++ runner prints through its own sources and the headers
			// its Dockerfile takes from runners/common.
			paths = nil
			for _, f := range runnerSourceFiles(t, dir) {
				switch filepath.Ext(f) {
				case ".cu", ".cuh", ".cc", ".h", ".cpp", ".hpp":
					paths = append(paths, f)
				}
			}
		}
		var src strings.Builder
		for _, p := range paths {
			if strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, "_test.cc") {
				continue
			}
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			src.Write(b)
		}
		cxx := !dirHasGoSources(t, dir)
		for _, k := range keys {
			// A C++ runner usually prints a key inside its format string:
			// "key=%.2f\n", or a later key of the same line.
			printed := strings.Contains(src.String(), `"`+k+`"`) ||
				(cxx && regexp.MustCompile(`[^A-Za-z0-9_]`+regexp.QuoteMeta(k)+`=`).MatchString(src.String()))
			if !printed {
				t.Errorf("runners/%s: the matrix asserts on %q, which no longer appears in the runner's sources — "+
					"rename it here, or the assertion checks a key nothing prints", dir, k)
			}
		}
	}
}

func checkDelegation(t *testing.T, dir, ref string) error {
	t.Helper()
	path, symbol, _ := strings.Cut(ref, ":")
	src, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("the delegated test file is missing: %v", err)
	}
	if symbol != "" {
		needle := symbol
		if strings.HasSuffix(path, ".go") {
			needle = "func " + symbol + "("
		}
		if !strings.Contains(string(src), needle) {
			return fmt.Errorf("%s no longer contains %s", path, needle)
		}
	}

	// A test of a package under internal/ covers a runner only through a
	// stamped copy of the source it tests: a zz_*.go the runner holds whose
	// header names that source. The stamp's own test fails when a copy drifts,
	// so the header is enough here.
	if rest, ok := strings.CutPrefix(filepath.ToSlash(path), "../internal/"); ok {
		pkg, file, _ := strings.Cut(rest, "/")
		if !strings.HasSuffix(file, "_test.go") {
			return fmt.Errorf("cannot tell what source %s tests", path)
		}
		source := "internal/" + pkg + "/" + strings.TrimSuffix(file, "_test.go") + ".go"
		stamped, _ := filepath.Glob(filepath.Join(dir, "zz_*.go"))
		for _, s := range stamped {
			b, err := os.ReadFile(s)
			if err != nil {
				return err
			}
			first, _, _ := strings.Cut(string(b), "\n")
			if strings.HasPrefix(first, "// Code generated ") && strings.Contains(first, " from "+source+". ") {
				return nil
			}
		}
		return fmt.Errorf("delegates to %s, which tests %s — and runners/%s holds no stamped copy of it",
			path, source, dir)
	}

	owner := strings.SplitN(filepath.ToSlash(path), "/", 2)[0]
	if owner == dir || !strings.Contains(filepath.ToSlash(path), "/") {
		return nil
	}
	// A test in ANOTHER runner's directory only covers this runner if what it
	// tests is the same source, byte for byte.
	base := filepath.Base(path)
	var under string
	switch {
	case strings.HasSuffix(base, "_test.go"):
		under = strings.TrimSuffix(base, "_test.go") + ".go"
	case strings.HasSuffix(base, "_test.cc"):
		under = strings.TrimSuffix(base, "_test.cc") + ".h"
	default:
		return fmt.Errorf("cannot tell what source %s tests", path)
	}
	theirs, err := os.ReadFile(filepath.Join(owner, under))
	if err != nil {
		return fmt.Errorf("%s tests %s/%s, which does not exist: %v", path, owner, under, err)
	}
	// A test in runners/common tests the shared copy itself; this runner is
	// covered when it COPYs that same file --from=common (#693).
	mine, err := readRunnerSource(t, dir, under)
	if err != nil {
		return fmt.Errorf("delegates to %s, which tests %s — and runners/%s holds no copy of it", path, under, dir)
	}
	if string(mine) != string(theirs) {
		return fmt.Errorf("delegates to %s, but runners/%s/%s differs from %s/%s, so that test proves nothing here",
			path, dir, under, owner, under)
	}
	return nil
}

func sortedMatrixKeys() []string {
	keys := make([]string, 0, len(conformanceMatrix))
	for k := range conformanceMatrix {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
