// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"
)

// bindThreadToNode is a variable so a test can run the per-node path on a host
// that cannot bind.
var bindThreadToNode = bindThreadToNodeOS

// nodeCoverage says how much of each NUMA node a run actually tested.
type nodeCoverage struct {
	// known is false when which node the memory landed on was not established
	// (binding unavailable on a multi-node host). Nothing is claimed then, and
	// the metrics are omitted so a gate on them fails closed.
	known bool
	// perNode holds the MiB tested on each node that completed, indexed like
	// sys.nodes; 0 for a node that did not complete.
	perNode []int64
}

// runAll runs the plan: one process per node when there are several and they
// can be bound, otherwise one unbound process.
func runAll(cfg config, p plan, sys sysInfo, em *emitter, logTo io.Writer) (satResult, time.Duration, error, nodeCoverage) {
	if len(p.nodes) < 2 {
		res, wall, err := runStressapptest(cfg, p, em, logTo)
		cov := nodeCoverage{known: len(sys.nodes) == 1}
		if cov.known && res.completed {
			cov.perNode = []int64{p.testMB}
		}
		return res, wall, err, cov
	}

	// Binding is probed before anything starts, so one node that refuses cannot
	// leave the others running a half-bound test.
	for _, n := range p.nodes {
		var berr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread() // never unlocked: the thread dies with this goroutine
			berr = bindThreadToNode(n)
		}()
		wg.Wait()
		if berr != nil {
			fmt.Fprintf(logTo, "memory-stress: cannot bind to NUMA node %d (%v); running one unbound test, per-node coverage is not reported\n", n.id, berr)
			res, wall, err := runStressapptest(cfg, p, em, logTo)
			return res, wall, err, nodeCoverage{}
		}
	}

	type outcome struct {
		res  satResult
		wall time.Duration
		err  error
	}
	outs := make([]outcome, len(p.nodes))
	// The per-node tests log concurrently; one writer serialises their lines.
	logTo = &lockedWriter{w: logTo}
	totalCPUs := 0
	for _, n := range p.nodes {
		totalCPUs += len(n.cpus)
	}
	var wg sync.WaitGroup
	for i, n := range p.nodes {
		sub := p
		sub.nodes, sub.nodeMB = nil, nil
		sub.testMB = p.nodeMB[i]
		sub.explicitSize = true // the per-node share is exact, not subject to the auto-sizing floor
		if totalCPUs > 0 && len(n.cpus) > 0 {
			sub.threads = max(1, p.threads*len(n.cpus)/totalCPUs)
		} else {
			sub.threads = max(1, p.threads/len(p.nodes))
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread() // never unlocked, see above
			if err := bindThreadToNode(n); err != nil {
				outs[i].err = fmt.Errorf("cannot bind to NUMA node %d: %w", n.id, err)
				return
			}
			outs[i].res, outs[i].wall, outs[i].err = runStressapptest(cfg, sub, em, logTo)
		}()
	}
	wg.Wait()

	var merged satResult
	var wall time.Duration
	var runErr error
	cov := nodeCoverage{known: true, perNode: make([]int64, len(p.nodes))}
	merged.completed = true
	merged.status = statusPass
	for i, o := range outs {
		// The first error stands, except that a SIGBUS anywhere replaces
		// it: decide() can judge that one against the EDAC counters, and
		// it must not be hidden behind another node's procedural failure.
		if o.err != nil && (runErr == nil || (errors.Is(o.err, errChildSIGBUS) && !errors.Is(runErr, errChildSIGBUS))) {
			runErr = fmt.Errorf("node %d: %w", p.nodes[i].id, o.err)
		}
		wall = max(wall, o.wall)
		mergeSat(&merged, o.res)
		if o.res.completed && o.err == nil {
			cov.perNode[i] = p.nodeMB[i]
		}
	}
	return merged, wall, runErr, cov
}

// mergeSat folds one node's result into the whole. Counters add, throughputs
// add (the nodes ran concurrently), and the outcome is the worst: a node that
// did not complete means the whole run did not.
func mergeSat(dst *satResult, r satResult) {
	dst.hardwareIncidents += r.hardwareIncidents
	dst.miscompares += r.miscompares
	dst.sdcDetections += r.sdcDetections
	dst.totalMBs += r.totalMBs
	dst.copyMBs += r.copyMBs
	dst.checkMBs += r.checkMBs
	dst.invertMBs += r.invertMBs
	dst.toolSeconds = max(dst.toolSeconds, r.toolSeconds)
	if !r.completed {
		dst.completed = false
	}
	rank := map[satStatus]int{statusPass: 0, statusUnknown: 1, statusFailProcedural: 2, statusFailHardware: 3}
	st := r.status
	if st == "" {
		st = statusUnknown
	}
	if rank[st] > rank[dst.status] {
		dst.status = st
	}
}

// emitNodeCoverage reports how much of every NUMA node was tested. The minimum
// is over ALL nodes, so a node that did not complete counts as 0 and a gate on
// the minimum fails closed.
func emitNodeCoverage(em *emitter, sys sysInfo, cov nodeCoverage) {
	if !sys.numaPresent && len(sys.nodes) == 0 {
		// No NUMA topology in this kernel: positively a single node.
		em.text("memory_nodes_covered", "n/a")
		em.text("memory_node_min_covered_pct", "n/a")
		return
	}
	if !cov.known || len(cov.perNode) != len(sys.nodes) {
		return
	}
	covered := 0
	minPct := 100.0 * 1e9
	for i, n := range sys.nodes {
		pct := 100 * float64(cov.perNode[i]) / (float64(n.freeBytes) / float64(mib))
		if cov.perNode[i] > 0 {
			covered++
		}
		if pct < minPct {
			minPct = pct
		}
		em.float(fmt.Sprintf("memory_node%d_covered_pct", n.id), pct)
	}
	em.int("memory_numa_nodes", int64(len(sys.nodes)))
	em.int("memory_nodes_covered", int64(covered))
	em.float("memory_node_min_covered_pct", minPct)
}

// lockedWriter serialises writes to w, so concurrent per-node tests can share
// one log stream without interleaving or racing inside it.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}
