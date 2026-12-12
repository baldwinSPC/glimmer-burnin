// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// gemm-sweep has two images for one kind: runners/gemm-sweep (NVIDIA) and
// runners/gemm-sweep-rocm (AMD), chosen per node through imagesByVendor and
// parsed by the ONE "gemm-sweep" alias table. A key the AMD image spells
// differently lands on a different canonical name, a per-variant threshold
// written against the NVIDIA name then fails closed on every AMD node, and the
// failure reads as a hardware verdict. So the AMD image's literal keys must be
// the NVIDIA image's, except for the identity keys that name an AMD concept.
//
// The fold keys both images print through one "%s=" loop are not literals and
// are not extracted; the loop's list is the same in both files, which the
// second half of this test checks directly.
var cxxKeyPattern = regexp.MustCompile(`"([a-z][a-z0-9_]*)=`)

func literalKeys(t *testing.T, path string) map[string]bool {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	out := map[string]bool{}
	for _, m := range cxxKeyPattern.FindAllStringSubmatch(string(src), -1) {
		out[m[1]] = true
	}
	if len(out) == 0 {
		t.Fatalf("no key literals found in %s; the extraction no longer matches the source", path)
	}
	return out
}

func TestGemmSweepRocmSpeaksTheNvidiaVocabulary(t *testing.T) {
	nvidia := literalKeys(t, filepath.Join("gemm-sweep", "gemm_sweep.cu"))
	amd := literalKeys(t, filepath.Join("gemm-sweep-rocm", "gemm_sweep_rocm.cc"))

	// AMD's names for the two identity facts NVIDIA expresses as a compute
	// capability and a CUDA arch string. Labels, never thresholds.
	amdOnly := map[string]string{
		"gfx_target":        "the part's compute target, in place of compute_cap (registered as gfxTarget)",
		"built_gfx_targets": "the offload list baked in at build time, in place of built_cuda_arch",
	}

	var keys []string
	for k := range amd {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if nvidia[k] {
			continue
		}
		if _, ok := amdOnly[k]; ok {
			continue
		}
		t.Errorf("gemm-sweep-rocm emits %q, which gemm-sweep does not: one kind, one vocabulary — "+
			"use the NVIDIA image's key or declare why it is AMD-only here", k)
	}
	for k := range amdOnly {
		if !amd[k] {
			t.Errorf("amdOnly lists %q, which gemm-sweep-rocm no longer emits; remove the entry", k)
		}
	}
	for _, k := range keys {
		res := runner.Parse("gemm-sweep", k+"=1", 0)
		if len(res.InvalidNames) != 0 {
			t.Errorf("gemm-sweep-rocm key %q normalises to a name the contract rejects: %v", k, res.InvalidNames)
		}
	}

	// The fold loop: identical key lists, so both images print the same folded
	// metrics. Extracted as the brace-enclosed list after `for (const char *key :`.
	foldList := regexp.MustCompile(`for \(const char \*key :\s*\{([^}]*)\}`)
	listOf := func(path string) string {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		m := foldList.FindSubmatch(src)
		if m == nil {
			t.Fatalf("%s: no `for (const char *key : {...})` fold loop found", path)
		}
		return string(m[1])
	}
	quoted := regexp.MustCompile(`"([a-z_]+)"`)
	nv := quoted.FindAllString(listOf(filepath.Join("gemm-sweep", "gemm_sweep.cu")), -1)
	am := quoted.FindAllString(listOf(filepath.Join("gemm-sweep-rocm", "gemm_sweep_rocm.cc")), -1)
	if len(nv) == 0 || len(nv) != len(am) {
		t.Fatalf("fold key lists differ in length: gemm-sweep %v, gemm-sweep-rocm %v", nv, am)
	}
	for i := range nv {
		if nv[i] != am[i] {
			t.Errorf("fold key %d is %s in gemm-sweep and %s in gemm-sweep-rocm", i, nv[i], am[i])
		}
	}
}
