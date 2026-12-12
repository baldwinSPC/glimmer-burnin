// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Defaults.
//
// defaultDurationSeconds is deliberately much larger than memory-stress's own
// 600s default: memtest86+-style bit-fade faults are a function of how long a
// cell sits UNREFRESHED-BY-ACCESS, not of how much traffic crosses it, and a
// short hold proves nothing about a defect that only shows up after minutes.
// This is a fallback for the rare bare-CLI invocation with no
// BURNIN_DURATION_SECONDS at all; the operator always sets one.
const (
	defaultDurationSeconds = 3600
	defaultFraction        = 0.50
	defaultMinMB           = 256

	mib int64 = 1 << 20
)

// Reserve, in seconds: time held back from the hold budget for allocating,
// filling and verifying the region — twice, once per pattern. That work is
// not free on a large region (a full scan at a few GB/s is still seconds on a
// multi-GiB buffer), and charging it against the hold budget would silently
// shrink what the operator asked to hold for.
const (
	minReserveSeconds = 15
	maxReserveSeconds = 120
	// hardCapGraceSeconds mirrors memory-stress's own: how long past
	// BURNIN_DURATION_SECONDS the wrapper lets itself live before ending the
	// run on its own terms, inside the pod's activeDeadlineSeconds grace, so a
	// wedged run's metrics still reach stdout instead of being taken by a
	// kubelet SIGKILL.
	hardCapGraceSeconds = 60
)

// The cost model for allocate, fill and verify.
//
// The reserve used to be capped at maxReserveSeconds whatever the region was,
// and verification was one single-threaded byte loop. On a 1 to 2 TB host the
// auto-sized region (half of what is available) could not be filled and
// verified inside any reserve the cap allowed, so the run hit its own hard cap
// and reported an Error for every large node. The reserve is now derived from
// the region, and the region is shrunk (auto-sized) or refused (explicit) when
// the work cannot fit.
//
// The rate is deliberately pessimistic: one GiB/s per worker is far below what
// a word compare or a memmove achieves, because the first touch of a fresh
// region pays page faults and zeroing, and an estimate that errs slow only
// costs some coverage on the largest hosts, never a hard-cap Error.
const (
	assumedBytesPerSecondPerWorker = 1 << 30
	// maxModelWorkers stops the model crediting more parallelism than memory
	// bandwidth delivers: past a few dozen threads a node is bandwidth-bound.
	maxModelWorkers = 32
	// workPasses is how many times the whole region is touched: the first
	// touch at allocation, then fill and verify for each pattern.
	workPasses = 1 + 2*len(patternBytes)
	// workMargin pads the estimate for everything the model leaves out.
	workMargin = 1.25
)

// minHoldSeconds is the floor a PER-PATTERN hold must clear, whichever
// surface set it (auto-derived from BURNIN_DURATION_SECONDS, or an explicit
// BURNIN_RETENTION_HOLD_SECONDS). Below it this is not a retention test at
// all — it is an immediate verify, which runners/memory-stress already
// covers a different way — so this refuses rather than silently running a
// test that answers a different question than the one its own name promises.
//
// A variable rather than a constant only so a test can shrink it — the same
// reason memory-stress's own hardCapGrace is a var: the floor's ENFORCEMENT
// is what a test needs to exercise, not 30 real seconds of waiting for it.
var minHoldSeconds = 30

// patternBytes are the two fill values, in order: a value and its bitwise
// complement over the SAME memory cells, the shape memtest86+'s own bit-fade
// test uses. Testing a cell stuck-at-1 needs a pattern with a 0 there; testing
// stuck-at-0 needs the opposite — one pattern alone can only ever find half
// the possible stuck-bit faults.
var patternBytes = [2]byte{0xFF, 0x00}

// config is the runner's tunable surface. Every field has a default that is
// sound on an untuned node; nothing here is required.
type config struct {
	durationSeconds int
	// regionMB, when > 0, is an explicit region size and overrides
	// auto-sizing entirely — obeyed as asked, not clamped, the same rule
	// memory-stress's BURNIN_MEMORY_MB follows and for the same reason:
	// clamping would silently test less memory than the profile says it does.
	regionMB int64
	// fraction of the usable memory budget to allocate when auto-sizing. The
	// remainder is headroom for the page cache, the runtime's own bookkeeping
	// and whatever else shares the cgroup — allocating the whole budget gets
	// the container OOM-killed, which reports as an infrastructure Error and
	// spends the run's time without judging the hardware.
	fraction float64
	minMB    int64
	// holdSeconds, when > 0, is an explicit PER-PATTERN hold and overrides the
	// budget-derived one entirely.
	holdSeconds int
}

type getenvFunc func(string) (string, bool)

func loadConfig(getenv getenvFunc) (config, error) {
	cfg := config{fraction: defaultFraction, minMB: defaultMinMB}

	duration, err := intVar(getenv, "BURNIN_DURATION_SECONDS", defaultDurationSeconds, 1, 1<<31-1)
	if err != nil {
		return config{}, err
	}
	cfg.durationSeconds = int(duration)

	if cfg.regionMB, err = intVar(getenv, "BURNIN_RETENTION_MB", 0, 0, 1<<40); err != nil {
		return config{}, err
	}
	if cfg.fraction, err = floatVar(getenv, "BURNIN_RETENTION_FRACTION", defaultFraction, 0.01, 1.0); err != nil {
		return config{}, err
	}
	if cfg.minMB, err = intVar(getenv, "BURNIN_RETENTION_MIN_MB", defaultMinMB, 1, 1<<40); err != nil {
		return config{}, err
	}
	hold, err := intVar(getenv, "BURNIN_RETENTION_HOLD_SECONDS", 0, 0, 1<<31-1)
	if err != nil {
		return config{}, err
	}
	cfg.holdSeconds = int(hold)

	return cfg, nil
}

// intVar reads an integer environment variable.
//
// A malformed or out-of-range value is an error rather than a silent fall
// back to the default — a typo here must be found at the first run, not
// discovered months later as a fleet accepted on a default nobody chose.
func intVar(getenv getenvFunc, name string, def, minimum, maximum int64) (int64, error) {
	raw, ok := getenv(name)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not an integer", name, raw)
	}
	if v < minimum || v > maximum {
		return 0, fmt.Errorf("%s=%d is outside the accepted range [%d, %d]", name, v, minimum, maximum)
	}
	return v, nil
}

func floatVar(getenv getenvFunc, name string, def, minimum, maximum float64) (float64, error) {
	raw, ok := getenv(name)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a number", name, raw)
	}
	if v < minimum || v > maximum {
		return 0, fmt.Errorf("%s=%v is outside the accepted range [%v, %v]", name, v, minimum, maximum)
	}
	return v, nil
}

// plan is the concrete test one execution will run.
type plan struct {
	regionMB int64
	// workers is how many goroutines fill and verify the region.
	workers int
	// reserveSeconds is the time budgeted for allocate, fill and verify across
	// both patterns, derived from the region size.
	reserveSeconds int
	// nodes and nodeMB, with two or more NUMA nodes holding memory, split the
	// region across them in proportion to each node's free memory; the region is
	// bound node by node so every node's DIMMs are tested. nodeMB sums to
	// regionMB. Empty means one unbound region.
	nodes  []numaNode
	nodeMB []int64
	// shrunk records that auto-sizing reduced the region below the configured
	// fraction of the budget so the work fits the duration.
	shrunk bool
	// holdSeconds is PER PATTERN — the same value is held for both
	// patternBytes entries.
	holdSeconds int
	// explicitRegion/explicitHold record which surface chose each value, so
	// the log can say why a floor did or did not apply.
	explicitRegion bool
	explicitHold   bool
}

// baseReserveSeconds is the lower bound on the reserve: a tenth of the duration,
// within [minReserveSeconds, maxReserveSeconds]. It is what the reserve was for
// every host before the region size was taken into account, and it still
// covers small hosts exactly as before.
func baseReserveSeconds(duration int) int {
	r := duration / 10
	if r < minReserveSeconds {
		r = minReserveSeconds
	}
	if r > maxReserveSeconds {
		r = maxReserveSeconds
	}
	return r
}

// modelWorkers is how many workers the cost model credits.
func modelWorkers(cpus int) int {
	if cpus < 1 {
		return 1
	}
	if cpus > maxModelWorkers {
		return maxModelWorkers
	}
	return cpus
}

// workSeconds is the estimated time to allocate, fill and verify a region of
// the given size across every pattern, padded by workMargin.
func workSeconds(regionBytes int64, workers int) int {
	rate := float64(assumedBytesPerSecondPerWorker) * float64(workers)
	return int(math.Ceil(float64(workPasses) * float64(regionBytes) / rate * workMargin))
}

// reserveSeconds is how much of the duration budget is held back from the hold
// for allocating, filling and verifying the region — across BOTH patterns,
// since the operation happens twice. It is never below the base reserve, and
// above it grows with the region.
func reserveSeconds(duration int, regionBytes int64, workers int) int {
	r := baseReserveSeconds(duration)
	if w := workSeconds(regionBytes, workers); w > r {
		r = w
	}
	return r
}

// planRun decides the test region and the per-pattern hold, or refuses with a
// verdict-carrying error.
func planRun(cfg config, sys sysInfo) (plan, error) {
	var p plan
	p.workers = sys.cpus
	if p.workers < 1 {
		p.workers = 1
	}
	model := modelWorkers(p.workers)

	budget := sys.memAvailableBytes
	if sys.limitBytes > 0 && sys.limitBytes < budget {
		budget = sys.limitBytes
	}

	if cfg.regionMB > 0 {
		p.regionMB = cfg.regionMB
		p.explicitRegion = true
	} else {
		p.regionMB = int64(float64(budget)*cfg.fraction) / mib
		if p.regionMB < cfg.minMB {
			return plan{}, tooSmallRegion(cfg, sys, p.regionMB)
		}
		if cfg.holdSeconds <= 0 {
			// Shrink to what can be filled and verified while still leaving
			// every pattern its minimum hold. An explicit hold is not shrunk
			// for: the operator chose it, and it is checked below.
			spare := cfg.durationSeconds - len(patternBytes)*minHoldSeconds
			if spare > 0 {
				rate := float64(assumedBytesPerSecondPerWorker) * float64(model)
				maxMB := int64(float64(spare) * rate / (float64(workPasses) * workMargin) / float64(mib))
				if maxMB < p.regionMB {
					p.regionMB = maxMB
					p.shrunk = true
					if p.regionMB < cfg.minMB {
						return plan{}, &runnerError{code: exitError, msg: fmt.Sprintf(
							"BURNIN_DURATION_SECONDS=%d leaves time to fill and verify only %d MiB on this node, "+
								"below the %d MiB minimum test region — raise BURNIN_DURATION_SECONDS; this node's "+
								"memory was not judged", cfg.durationSeconds, maxMB, cfg.minMB)}
					}
				}
			}
		}
	}

	if len(sys.nodes) >= 2 {
		p.nodes = sys.nodes
		p.nodeMB = splitMBByNode(p.regionMB, sys.nodes)
		var sum int64
		for _, mb := range p.nodeMB {
			sum += mb
		}
		p.nodeMB[len(p.nodeMB)-1] += p.regionMB - sum // flooring remainder
	}

	p.reserveSeconds = reserveSeconds(cfg.durationSeconds, p.regionMB*mib, model)

	if cfg.holdSeconds > 0 {
		if cfg.holdSeconds < minHoldSeconds {
			return plan{}, &runnerError{code: exitError, msg: fmt.Sprintf(
				"BURNIN_RETENTION_HOLD_SECONDS=%d is below the %ds floor — a shorter hold is an "+
					"immediate verify, not a retention test; runners/memory-stress already covers that",
				cfg.holdSeconds, minHoldSeconds)}
		}
		p.holdSeconds = cfg.holdSeconds
		p.explicitHold = true
		// The wrapper ends a run at duration + hardCapGraceSeconds, so a plan
		// that cannot finish before then is doomed; refuse it up front and say
		// why instead of letting the hard cap report it as an interruption.
		if need := p.reserveSeconds + len(patternBytes)*p.holdSeconds; need > cfg.durationSeconds+hardCapGraceSeconds {
			return plan{}, &runnerError{code: exitError, msg: fmt.Sprintf(
				"a %d MiB region needs about %ds to fill and verify plus %d patterns x %ds of hold, which cannot "+
					"finish inside BURNIN_DURATION_SECONDS=%d — shorten BURNIN_RETENTION_HOLD_SECONDS, shrink "+
					"BURNIN_RETENTION_MB or raise the duration; this node's memory was not judged",
				p.regionMB, p.reserveSeconds, len(patternBytes), p.holdSeconds, cfg.durationSeconds)}
		}
	} else {
		remaining := cfg.durationSeconds - p.reserveSeconds
		perPattern := remaining / len(patternBytes)
		if perPattern < minHoldSeconds {
			return plan{}, &runnerError{code: exitError, msg: fmt.Sprintf(
				"BURNIN_DURATION_SECONDS=%d leaves only %ds per pattern after a %ds allocate/fill/verify "+
					"reserve across %d patterns — below the %ds floor a hold needs to test retention rather "+
					"than merely verify a write; raise BURNIN_DURATION_SECONDS, shrink BURNIN_RETENTION_MB or "+
					"set BURNIN_RETENTION_HOLD_SECONDS explicitly",
				cfg.durationSeconds, perPattern, p.reserveSeconds, len(patternBytes), minHoldSeconds)}
		}
		p.holdSeconds = perPattern
	}

	return p, nil
}

// tooSmallRegion decides what "there is not enough memory to test" means.
//
// The two cases are not the same verdict and must not be collapsed — the
// same split memory-stress's own tooSmall makes, and for the same reason: a
// cgroup limit in force means somebody configured this pod and the node's own
// memory is untouched by the question (an Error, naming the knob to turn); no
// limit and a genuinely small machine means the test does not apply (a Skip).
func tooSmallRegion(cfg config, sys sysInfo, regionMB int64) error {
	if sys.limitBytes > 0 {
		return &runnerError{code: exitError, msg: fmt.Sprintf(
			"the pod's memory limit of %d MiB leaves only %d MiB testable, below the %d MiB minimum "+
				"test region — raise spec.resources.limits.memory or set BURNIN_RETENTION_MB; this "+
				"node's memory was not judged",
			sys.limitBytes/mib, regionMB, cfg.minMB)}
	}
	return &runnerError{code: exitSkip, msg: fmt.Sprintf(
		"node has %d MiB of usable host memory, which leaves %d MiB testable — below the %d MiB "+
			"minimum test region",
		sys.memAvailableBytes/mib, regionMB, cfg.minMB)}
}

// runnerError is an error that already knows which exit code it deserves.
type runnerError struct {
	code int
	msg  string
}

func (e *runnerError) Error() string { return e.msg }
