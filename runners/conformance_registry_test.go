// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// #629's "done when": ADDING A RUNNER WITHOUT A CONFORMANCE SUITE FAILS CI.
//
// A runner is named in three places, and any one of them is enough for it to
// reach a node: a directory under runners/ (CI's runner-images job builds
// every one), a built-in TestKind (pkg/contract.BuiltInKinds, which the
// operator resolves to an image), and a published image
// (pkg/runnerimages.PublishedRunners). This walks all three and asks of every
// runner it finds that it has a conformance row accounting for every required
// fault — and, for a C++/CUDA/HIP runner, whose entry logic only the host
// harness can execute, that it is built and run there.

// runnerRegistry is every place a runner is named.
type runnerRegistry struct {
	// dirs are runners/<dir>; goSources says which of them are Go runners.
	dirs      []string
	goSources map[string]bool
	kinds     []contract.TestKind
	// images maps a published image's build directory to its reference.
	images map[string]string
}

func liveRunnerRegistry(t *testing.T) runnerRegistry {
	t.Helper()
	reg := runnerRegistry{dirs: runnerDirs(t), goSources: map[string]bool{}, kinds: contract.BuiltInKinds,
		images: runnerimages.PublishedRunners()}
	for _, d := range reg.dirs {
		reg.goSources[d] = dirHasGoSources(t, d)
	}
	return reg
}

// hostHarnessed reports whether a C++ runner's real sources are built and run
// on the host: by the generic host harness or by the CUDA soak harness.
func hostHarnessed(dir string) bool {
	if _, ok := hostRunners[dir]; ok {
		return true
	}
	for _, r := range soakRunners {
		if r.dir == dir {
			return true
		}
	}
	return false
}

// conformanceMisses lists every runner the registry names that the suite does
// not cover, and why. An empty list is the only passing answer.
func conformanceMisses(reg runnerRegistry, matrix map[string]conformance, harnessed func(string) bool) []string {
	named := map[string][]string{}
	for _, d := range reg.dirs {
		named[d] = append(named[d], "a directory under runners/, which CI's runner-images job builds")
	}
	for _, k := range reg.kinds {
		if k == contract.KindCustom {
			continue // any image at all; this project ships no runner for it
		}
		named[string(k)] = append(named[string(k)], "built-in TestKind "+string(k))
	}
	for dir, ref := range reg.images {
		named[dir] = append(named[dir], "published image "+ref)
	}

	var misses []string
	names := make([]string, 0, len(named))
	for n := range named {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		where := strings.Join(named[name], "; ")
		row, ok := matrix[name]
		if !ok {
			misses = append(misses, fmt.Sprintf("%s (%s) has no conformance row", name, where))
			continue
		}
		for _, id := range requiredCases {
			if !caseAccounted(row, id) {
				misses = append(misses, fmt.Sprintf("%s (%s) does not account for %q", name, where, id))
			}
		}
		isGo, known := reg.goSources[name]
		if !known {
			misses = append(misses, fmt.Sprintf("%s (%s) has no directory under runners/, so nothing builds it "+
				"and nothing tests it", name, where))
			continue
		}
		if !isGo && !harnessed(name) {
			misses = append(misses, fmt.Sprintf("%s (%s) is a C++ runner that the host harness does not build "+
				"and run (hostharness_test.go)", name, where))
		}
		if isGo && len(row.exec) == 0 {
			misses = append(misses, fmt.Sprintf("%s (%s) is a Go runner whose row executes nothing", name, where))
		}
	}
	return misses
}

func caseAccounted(row conformance, id caseID) bool {
	for _, c := range row.exec {
		if c.id == id {
			return true
		}
	}
	return len(row.delegated[id]) > 0 || row.notApplicable[id] != "" || row.gaps[id] != ""
}


func TestEveryRegisteredRunnerHasAConformanceSuite(t *testing.T) {
	reg := liveRunnerRegistry(t)
	if len(reg.dirs) < 20 || len(reg.kinds) < 20 || len(reg.images) == 0 {
		t.Fatalf("the registry walk found %d directories, %d kinds and %d images; it is not reading the registry",
			len(reg.dirs), len(reg.kinds), len(reg.images))
	}
	for _, m := range conformanceMisses(reg, conformanceMatrix, hostHarnessed) {
		t.Error(m)
	}
}

// TestAnUnregisteredRunnerFailsTheSuite proves the walk above can fail: a fake
// runner added to each registry in turn, with no conformance row, is named.
func TestAnUnregisteredRunnerFailsTheSuite(t *testing.T) {
	const fake = "conformance-fake-runner"
	live := liveRunnerRegistry(t)
	// Judged against what the live registry already misses, so this test says
	// only whether the fake is caught (the test above owns the rest).
	baseline := map[string]bool{}
	for _, m := range conformanceMisses(live, conformanceMatrix, hostHarnessed) {
		baseline[m] = true
	}
	newMisses := func(misses []string) []string {
		var out []string
		for _, m := range misses {
			if !baseline[m] {
				out = append(out, m)
			}
		}
		return out
	}
	for _, via := range []string{"directory", "kind", "image"} {
		t.Run(via, func(t *testing.T) {
			reg := runnerRegistry{dirs: append([]string{}, live.dirs...), goSources: map[string]bool{},
				kinds: append([]contract.TestKind{}, live.kinds...), images: map[string]string{}}
			for k, v := range live.goSources {
				reg.goSources[k] = v
			}
			for k, v := range live.images {
				reg.images[k] = v
			}
			switch via {
			case "directory":
				reg.dirs = append(reg.dirs, fake)
				reg.goSources[fake] = false
			case "kind":
				reg.kinds = append(reg.kinds, contract.TestKind(fake))
			case "image":
				reg.images[fake] = "ghcr.io/example/" + fake + ":v0"
			}
			misses := newMisses(conformanceMisses(reg, conformanceMatrix, hostHarnessed))
			if len(misses) != 1 || !strings.HasPrefix(misses[0], fake+" ") ||
				!strings.Contains(misses[0], "has no conformance row") {
				t.Errorf("a runner added as a %s with no conformance row should be the one miss; got %q", via, misses)
			}
		})
	}

	// A row is not enough: a C++ runner the host harness does not run, and a
	// row that leaves a required fault unaccounted for, are misses too.
	reg := live
	reg.dirs = append(append([]string{}, live.dirs...), fake)
	reg.goSources = map[string]bool{fake: false}
	for k, v := range live.goSources {
		reg.goSources[k] = v
	}
	matrix := map[string]conformance{}
	for k, v := range conformanceMatrix {
		matrix[k] = v
	}
	matrix[fake] = conformance{gaps: map[caseID]string{caseNoDevice: "not yet"}}
	misses := newMisses(conformanceMisses(reg, matrix, hostHarnessed))
	var mine []string
	for _, m := range misses {
		if strings.HasPrefix(m, fake+" ") {
			mine = append(mine, m)
		}
	}
	if len(mine) != len(misses) || len(mine) != len(requiredCases) {
		t.Errorf("a C++ runner with a one-case row and no host build should miss the %d other required cases "+
			"and the host harness; got %q", len(requiredCases)-1, misses)
	}
}
