// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Several Go runners still carry byte-identical copies of the same source file.
//
// The shared C++ headers and build scripts live in runners/common, one copy
// each, reached through a BuildKit named context (sharedtree_test.go, #693).
// What is still copied is Go: each runner is a main package of the root module,
// and each image builds a throwaway module from the runner's own directory, so
// a Go file cannot be taken from runners/common without the runner losing it
// from its package. Those copies are guarded here. Shared .h names are still
// swept too, because two runners may each own a header of the same name on
// purpose (arch_match.h below).
//
// pins_test.go already cites this duplication as the precedent for accepting
// other duplication — and until now NOTHING CHECKED IT. Four files were copied
// across three fabric runners with no guard, so a fix to `rdma.go` in one runner
// would leave the identical bug in the other two, and the only way to notice
// would be for someone to hit it twice.
//
// "Duplication that cannot be removed is duplication that has to be checked" is
// the rule this file enforces, and it is derived rather than listed: any
// filename appearing in more than one runner directory must either be identical
// everywhere, or appear in divergent below with the reason it differs. A new
// shared file is picked up automatically; a new divergence has to be declared.

// perRunner are filenames that are each runner's OWN, not a shared source that
// happens to share a name. Every runner has a main.go and no two are alike;
// treating that as drift would bury the real signal under nine entries.
var perRunner = map[string]bool{
	"main.go":   true,
	"config.go": true, // each runner's own settings struct, not shared logic that happened to share a name
}

// divergent are filenames whose copies deliberately differ, with why.
//
// A divergence is a real design decision every time it appears here. It is NOT
// a place to park drift: the entry has to say what makes the copies different,
// so a reader can tell "these two runners answer a question differently" from
// "somebody edited one and forgot the other".
var divergent = map[string]string{
	"rendezvous.go": "nccl speaks the GROUP contract (BURNIN_RANK/NRANKS/ROOT_HOST); " +
		"ib-write-bw and gpudirect-rdma speak the PAIR contract (BURNIN_ROLE/PEER_HOST). " +
		"Different rendezvous, so different code — not drift.",
	"rdma.go": "nccl's copy is a DELIBERATE fork as of #489: it answers 'which rail(s)' " +
		"rather than 'which single port', because NCCL's transport natively stripes a " +
		"communicator across every HCA named in NCCL_IB_HCA — a question ib-write-bw, " +
		"gpudirect-rdma and fabric-soak never need to ask, since each measures ONE " +
		"connection at a time. nccl's fork ADDS selectRailPorts/classifyRails/" +
		"agreeingGIDIndex alongside the same discoverPorts/selectPort/resolveGID the " +
		"other three still carry unchanged, and falls back to that identical " +
		"single-device answer on any node with no qualifying multi-rail subnet.",
	"arch_match.h": "compute-smoke and compute-smoke-sm10x answer the KERNEL-family question " +
		"differently on purpose (kKernelFamilyMajor 12 vs 10, and the wrong-family message that " +
		"names the other image): each image's source implements exactly one of the two " +
		"instruction paths. scopeOf, archMatch and the exit contract are meant to stay identical, " +
		"and both copies' arch_match_test.cc assert them — see issue #10.",
	"memlock.go": "nccl REFUSES when RLIMIT_MEMLOCK is too small; ib-write-bw and " +
		"gpudirect-rdma SIZE THEMSELVES to fit it. Two defensible policies for the " +
		"same limit, and the runners chose differently on purpose.",

	// The report/finish plumbing was copied from dcgm-diag on purpose (same
	// ordered key=value writer, same metrics-before-marker rule); what differs
	// is the key constants and the emittedKeys table, which are each runner's
	// own vocabulary. rvs-diag has no exit 2, so it has no skip marker either.
	"report.go": "dcgm-diag and rvs-diag share the ordered key=value writer and finish(); " +
		"the key constants and emittedKeys table are each kind's own vocabulary.",
}

func TestSharedRunnerSourcesDoNotDrift(t *testing.T) {
	dirs := runnerDirs(t)

	// filename -> digest -> the runners carrying that exact content.
	byName := map[string]map[string][]string{}

	for _, d := range dirs {
		names, err := sourceNames(d)
		if err != nil {
			t.Fatalf("reading %s: %v", d, err)
		}
		for _, name := range names {
			if perRunner[name] ||
				strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, "_test.cc") {
				continue
			}
			// Only source files can be shared; a Dockerfile or README is
			// per-runner by nature and differs legitimately everywhere. A
			// shared header or build script has one copy, in runners/common,
			// and sharedtree_test.go fails a runner that grows its own.
			if !strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, ".h") {
				continue
			}

			body, err := os.ReadFile(filepath.Join(d, name))
			if err != nil {
				t.Fatalf("reading %s/%s: %v", d, name, err)
			}
			sum := sha256.Sum256(body)
			digest := hex.EncodeToString(sum[:8])

			if byName[name] == nil {
				byName[name] = map[string][]string{}
			}
			byName[name][digest] = append(byName[name][digest], d)
		}
	}

	shared := 0
	for _, name := range sortedNames(byName) {
		groups := byName[name]

		// How many runners carry this filename at all.
		carriers := 0
		for _, dirs := range groups {
			carriers += len(dirs)
		}
		if carriers < 2 {
			continue // not shared; nothing to keep in step
		}
		shared++

		if len(groups) == 1 {
			continue // one digest, every copy identical — the good case
		}

		why, declared := divergent[name]
		if !declared {
			t.Errorf("%s exists in %d runners with %d DIFFERENT contents:\n%s\n"+
				"Either bring the copies back into line, or add %q to the divergent map in this file "+
				"with the reason they differ. A silent divergence means a fix landing in one runner and "+
				"not the others, which is invisible until somebody hits the same bug twice.",
				name, carriers, len(groups), describe(groups), name)
			continue
		}
		t.Logf("%s diverges deliberately across %d runners: %s", name, carriers, why)
	}

	// Asserted rather than assumed: a refactor that stopped sharing anything
	// would empty this sweep and leave it passing while checking nothing.
	if shared == 0 {
		t.Fatal("found no source file shared between runners, which cannot be right — " +
			"if the duplication genuinely ended, remove this guard with it")
	}
}

// sourceNames lists a runner directory's files, and those one level down in
// its subdirectories as "sub/name". The subdirectory level is not optional:
// kmsg/kmsg_watch.h and kmsg/kernsig_table.h are shared by a dozen runners, and
// a sweep of the top level alone let four of them keep a stale copy of both
// while every other copy moved on. testdata holds fixtures, not sources.
func sourceNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, e.Name())
			continue
		}
		if e.Name() == "testdata" {
			continue
		}
		sub, err := os.ReadDir(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		for _, f := range sub {
			if !f.IsDir() {
				out = append(out, e.Name()+"/"+f.Name())
			}
		}
	}
	return out, nil
}

// TestEveryDeclaredDivergenceIsReal keeps the divergent map honest in the other
// direction.
//
// An entry that no longer describes anything is worse than no entry: it reads
// as a considered decision about the current code while describing code that
// has since been unified or deleted, and the next person to touch those files
// trusts it.
func TestEveryDeclaredDivergenceIsReal(t *testing.T) {
	dirs := runnerDirs(t)

	for name, why := range divergent {
		digests := map[string]bool{}
		carriers := 0
		for _, d := range dirs {
			body, err := os.ReadFile(filepath.Join(d, name))
			if err != nil {
				continue
			}
			carriers++
			sum := sha256.Sum256(body)
			digests[hex.EncodeToString(sum[:8])] = true
		}

		switch {
		case carriers == 0:
			t.Errorf("divergent lists %q, which no runner carries any more. Remove the entry: "+
				"a stale reason reads as a decision about code that is gone.\n  was: %s", name, why)
		case carriers == 1:
			t.Errorf("divergent lists %q, which only one runner carries now. Nothing can diverge "+
				"from itself; remove the entry.\n  was: %s", name, why)
		case len(digests) == 1:
			t.Errorf("divergent lists %q, but every copy is now IDENTICAL. If they were unified "+
				"deliberately, remove the entry so the guard starts holding them in step.\n  was: %s",
				name, why)
		}
	}
}

func describe(groups map[string][]string) string {
	var lines []string
	for digest, dirs := range groups {
		sort.Strings(dirs)
		lines = append(lines, fmt.Sprintf("  %s  %s", digest, strings.Join(dirs, ", ")))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func sortedNames(m map[string]map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// pinnedShared are copies that MUST exist, byte-identical, in every runner
// listed. The sweep above only compares files that happen to share a name, so a
// copy renamed or deleted in one runner silently leaves it; and it skips
// _test.go files, so the ABI test that travels with a reader is not covered.
var pinnedShared = map[string][]string{
	// The NVMe SMART reader (#539): disk-io's, read by host-health too.
	"nvme.go":            {"disk-io", "host-health"},
	"nvme_linux.go":      {"disk-io", "host-health"},
	"nvme_other.go":      {"disk-io", "host-health"},
	"nvme_linux_test.go": {"disk-io", "host-health"},
}

func TestPinnedSharedFilesAreIdentical(t *testing.T) {
	for _, name := range pinnedNames() {
		var want []byte
		for i, r := range pinnedShared[name] {
			got, err := os.ReadFile(filepath.Join(r, name))
			if err != nil {
				t.Errorf("%s/%s: %v — this copy is pinned in pinnedShared", r, name, err)
				continue
			}
			if i == 0 {
				want = got
				continue
			}
			if string(got) != string(want) {
				t.Errorf("%s/%s differs from %s/%s; the copies are pinned byte-identical",
					r, name, pinnedShared[name][0], name)
			}
		}
	}
}

func pinnedNames() []string {
	out := make([]string, 0, len(pinnedShared))
	for k := range pinnedShared {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sharedPairs are shared headers whose SHARING is the design, named so it
// cannot quietly end. runners/common holds one copy, so the copies can no
// longer differ; what can still happen is one runner growing its own fork, or
// dropping the file, and its sibling then answering the question by different
// rules with nothing failing. Each runner listed must take the file from
// runners/common.
var sharedPairs = map[string][]string{
	// compute-smoke-rocm's MFMA kernels index with gemm-sweep-rocm's CDNA lane
	// layout; a wrong layout does not crash, it fails a healthy part.
	"tile_layout.h": {"gemm-sweep-rocm", "compute-smoke-rocm"},
	// vram-pattern-rocm's patterns, fault keys, range accounting and coverage
	// arithmetic ARE the NVIDIA runner's (#649), so one set of unit tests
	// covers both vendors.
	"vram_pattern.h": {"vram-pattern", "vram-pattern-rocm"},
	"vram_budget.h":  {"vram-pattern", "vram-pattern-rocm"},
	// pulse_core.h is the configuration refusals, step grid, FMA reference
	// values, verdict order and rack-alignment fold (#686); rack_barrier.h is
	// the Group start barrier both power-swing images meet at (#961). A mixed
	// rack runs as one group only while both images share them.
	"pulse_core.h":   {"power-swing", "power-swing-rocm"},
	"rack_barrier.h": {"power-swing", "power-swing-rocm"},
	// pcie-link-soak (#942): the sysfs reading, the downgrade rule, the AER
	// deltas and the verdict are one implementation on both vendors.
	"pcie_link.h":   {"pcie-link-soak", "pcie-link-soak-rocm"},
	"device_fold.h": {"pcie-link-soak", "pcie-link-soak-rocm"},
}

func TestNamedPairsTakeTheSharedCopy(t *testing.T) {
	names := make([]string, 0, len(sharedPairs))
	for name := range sharedPairs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(commonDir, name)); err != nil {
			t.Errorf("runners/common/%s is gone; %v depend on sharing it: %v", name, sharedPairs[name], err)
			continue
		}
		for _, dir := range sharedPairs[name] {
			if !commonFiles(dir)[name] {
				t.Errorf("runners/%s/Dockerfile does not COPY %s --from=common; it shares that header with %v "+
					"by design, so it must take the one copy rather than carry its own", dir, name, sharedPairs[name])
			}
		}
	}
}
