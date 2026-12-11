package controller

import (
	"fmt"
	"math/rand"
	"testing"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The pass index must answer exactly what the scan answers — the same result,
// and the FIRST one when several match — including after appends made during
// the pass, which is the only change execute makes to the slice.
func TestResultIndex_AgreesWithTheScanThroughAppends(t *testing.T) {
	rng := rand.New(rand.NewSource(636))
	tests := []string{"fp4", "soak", "nccl", "host"}
	nodes := []string{"a", "b", "c", "d", "e", "f"}
	randomResult := func() burninv1alpha1.TestResult {
		n := rng.Intn(3) // 0 nodes is the node-less (synthetic) shape
		res := burninv1alpha1.TestResult{Name: tests[rng.Intn(len(tests))]}
		for i := 0; i < n; i++ {
			res.Nodes = append(res.Nodes, nodes[rng.Intn(len(nodes))])
		}
		return res
	}

	for trial := 0; trial < 50; trial++ {
		run := &burninv1alpha1.BurnInRun{}
		for i := rng.Intn(20); i > 0; i-- {
			run.Status.Results = append(run.Status.Results, randomResult())
		}
		done := passIndex.track(run)
		for step := 0; step < 200; step++ {
			if rng.Intn(5) == 0 {
				run.Status.Results = append(run.Status.Results, randomResult())
			}
			test := tests[rng.Intn(len(tests))]
			node := ""
			if rng.Intn(4) != 0 {
				node = nodes[rng.Intn(len(nodes))]
			}
			got, want := resultFor(run, test, node), resultForScan(run, test, node)
			if got != want {
				t.Fatalf("trial %d step %d: resultFor(%q, %q) = %p, scan = %p", trial, step, test, node, got, want)
			}
		}
		done()
	}
}

// A slice replaced by a shorter one is not the slice the index describes.
func TestResultIndex_AShrunkSliceIsReindexed(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{}
	run.Status.Results = []burninv1alpha1.TestResult{
		{Name: "fp4", Nodes: []string{"a"}},
		{Name: "fp4", Nodes: []string{"b"}},
	}
	defer passIndex.track(run)()
	if resultFor(run, "fp4", "b") == nil {
		t.Fatal("setup: fp4/b not found")
	}
	run.Status.Results = []burninv1alpha1.TestResult{{Name: "fp4", Nodes: []string{"c"}}}
	if got := resultFor(run, "fp4", "b"); got != nil {
		t.Errorf("found fp4/b in a slice that no longer holds it: %+v", got)
	}
	if got := resultFor(run, "fp4", "c"); got == nil {
		t.Error("fp4/c not found after the slice was replaced")
	}
}

// Outside a pass nothing is indexed, so nothing can go stale.
func TestResultIndex_IsOnlyLiveForThePass(t *testing.T) {
	run := &burninv1alpha1.BurnInRun{}
	passIndex.track(run)()
	passIndex.mu.Lock()
	n := len(passIndex.byRun)
	passIndex.mu.Unlock()
	if n != 0 {
		t.Errorf("%d run(s) still indexed after their pass ended", n)
	}
}

// What a pass over a 1,000-node run costs in result lookups: every target of
// every test, a few lookups each. Run with -bench ResultFor.
func BenchmarkResultFor_1000Nodes(b *testing.B) {
	const nodeCount, testCount = 1000, 5
	run := &burninv1alpha1.BurnInRun{}
	for ti := 0; ti < testCount; ti++ {
		for n := 0; n < nodeCount; n++ {
			run.Status.Results = append(run.Status.Results, burninv1alpha1.TestResult{
				Name: fmt.Sprintf("test-%d", ti), Nodes: []string{fmt.Sprintf("node-%04d", n)},
			})
		}
	}
	sweep := func() {
		for ti := 0; ti < testCount; ti++ {
			name := fmt.Sprintf("test-%d", ti)
			for n := 0; n < nodeCount; n++ {
				if resultFor(run, name, fmt.Sprintf("node-%04d", n)) == nil {
					b.Fatal("missing result")
				}
			}
		}
	}
	b.Run("scan", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			sweep()
		}
	})
	b.Run("indexed", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			done := passIndex.track(run)
			sweep()
			done()
		}
	})
}
