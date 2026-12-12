package controller

import (
	"sync"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// passIndex makes resultFor constant-time inside one sweep of the plan.
//
// resultFor is a linear scan, and execute calls it several times for every
// execution unit it visits: at Node scope that is every target of every test,
// so one pass over a 1,000-node run did millions of string comparisons before
// it did any work (issue #636).
//
// THE INDEX LIVES FOR ONE PASS AND NO LONGER, and that is what makes it safe.
// Inside execute the only change ever made to status.results is an append —
// ensureResult and appendSettled — and an append never moves an earlier
// result's name or nodes, so indexing the new tail on the next lookup keeps
// the index exact. Outside a pass the run object is refreshed by status
// writes and re-reads, which can rewrite the slice in place; resultFor scans
// there, as it always did, and none of those callers loops over the fleet.
//
// Every hit is still checked against the result it points at, so a result
// edited in place in some way this file did not foresee falls back to the
// scan rather than returning the wrong result.
var passIndex = &resultIndex{byRun: map[*burninv1alpha1.BurnInRun]*runResultIndex{}}

type resultKey struct{ test, node string }

type runResultIndex struct {
	// indexed is how many leading results are in first.
	indexed int
	// first maps (test, node) — and (test, "") for "any node" — to the index
	// of the FIRST result that matches, which is the one the scan returns.
	first map[resultKey]int
}

type resultIndex struct {
	mu sync.Mutex
	// byRun is keyed by the run OBJECT, not its name: the index describes one
	// in-memory slice, and two reconciles never share a run object.
	byRun map[*burninv1alpha1.BurnInRun]*runResultIndex
}

// track turns indexing on for run until the returned func is called.
func (x *resultIndex) track(run *burninv1alpha1.BurnInRun) func() {
	x.mu.Lock()
	x.byRun[run] = &runResultIndex{first: map[resultKey]int{}}
	x.mu.Unlock()
	return func() {
		x.mu.Lock()
		delete(x.byRun, run)
		x.mu.Unlock()
	}
}

func (x *resultIndex) lookup(run *burninv1alpha1.BurnInRun, testName, node string) *burninv1alpha1.TestResult {
	x.mu.Lock()
	idx := x.byRun[run]
	if idx == nil {
		x.mu.Unlock()
		return resultForScan(run, testName, node)
	}
	results := run.Status.Results
	if idx.indexed > len(results) {
		// The slice shrank, so it is not the one this index describes.
		idx.indexed, idx.first = 0, map[resultKey]int{}
	}
	for ; idx.indexed < len(results); idx.indexed++ {
		res := &results[idx.indexed]
		if _, ok := idx.first[resultKey{res.Name, ""}]; !ok {
			idx.first[resultKey{res.Name, ""}] = idx.indexed
		}
		for _, n := range res.Nodes {
			if _, ok := idx.first[resultKey{res.Name, n}]; !ok {
				idx.first[resultKey{res.Name, n}] = idx.indexed
			}
		}
	}
	i, ok := idx.first[resultKey{testName, node}]
	x.mu.Unlock()
	if !ok {
		return nil
	}
	res := &results[i]
	if res.Name != testName || (node != "" && !containsString(res.Nodes, node)) {
		return resultForScan(run, testName, node)
	}
	return res
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
