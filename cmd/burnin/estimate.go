// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
)

const estimateUsage = `burnin plan estimate — wall-clock, node-hours and energy for a profile

USAGE
  burnin plan estimate -f suite.yaml --nodes N [flags]

FLAGS
  -f, --file              suite YAML (repeatable)
  --profile               which profile, when the suite declares more than one
  --nodes                 how many target nodes the run would cover (required)
  --max-concurrent-nodes  the run's cap (default 1, as the operator defaults it)
  --retry-on-error        retry budget per test; widens the "worst" column only
  --waves                 also print the per-wave timeline (which nodes, when)
  --node-watts            average per-node draw under load, for an energy figure

The arithmetic is docs/soaks.md's, per test: ceil(nodes / cap) waves of
repeats x duration, with a segmented soak rounded up to whole segments. A
concurrent group's members run at the same time, so the totals count the
group once, at its longest member. It does not model scheduling, image pulls
or cordon time; treat it as a floor.
`

func runEstimate(args []string, out io.Writer) error {
	var files multiFlag
	var profile string
	var nodes, cap, retries int
	var watts float64
	var waves bool
	fs := flag.NewFlagSet("plan estimate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, estimateUsage) }
	fs.Var(&files, "f", "suite YAML (repeatable)")
	fs.Var(&files, "file", "suite YAML (repeatable)")
	fs.StringVar(&profile, "profile", "", "which profile")
	fs.IntVar(&nodes, "nodes", 0, "target node count")
	fs.IntVar(&cap, "max-concurrent-nodes", 1, "concurrency cap")
	fs.IntVar(&retries, "retry-on-error", 0, "retry budget per test")
	fs.Float64Var(&watts, "node-watts", 0, "average per-node watts under load")
	fs.BoolVar(&waves, "waves", false, "also print which nodes run in each wave")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(files) == 0 || nodes < 1 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("pass -f suite.yaml and --nodes N"))
	}

	s, err := loadSuite(files)
	if err != nil {
		return exitWith(exitError, err)
	}
	p, err := s.profile(profile)
	if err != nil {
		return exitWith(exitError, err)
	}
	// Resolved without buildPlan: an estimate is arithmetic and must not probe
	// the machine it happens to run on.
	var tests []plan.Test
	for i, pt := range p.Spec.Tests {
		spec, name, err := s.resolveTest(p.Name, i, pt)
		if err != nil {
			return exitWith(exitError, err)
		}
		tests = append(tests, plan.ExpandVariants(name, spec, pt.Required == nil || *pt.Required, pt.Variants)...)
	}
	// Concurrent groups resolve as the operator resolves them: the shared
	// duration pinned on each member, the members contiguous, so the group is
	// costed as its longest member rather than the sum (#966).
	tests, err = plan.ApplyConcurrentGroups(tests, p.Spec.ConcurrentGroups)
	if err != nil {
		return exitWith(exitError, err)
	}
	e, err := plan.EstimateRun(plan.EstimateInput{
		Tests: tests, Targets: nodes, MaxConcurrentNodes: cap,
		RetryOnErrorLimit: retries, NodePowerWatts: watts,
	})
	if err != nil {
		return exitWith(exitError, err)
	}
	printEstimate(out, p.Name, e, retries > 0, watts > 0)
	if waves {
		printWaves(out, e)
	}
	return nil
}

func printEstimate(w io.Writer, profile string, e plan.Estimate, retries, energy bool) {
	fmt.Fprintf(w, "profile %s: %d nodes, maxConcurrentNodes %d\n\n", profile, e.Targets, e.Cap)
	fmt.Fprintf(w, "%-32s %-6s %5s %12s %5s %14s\n", "TEST", "SCOPE", "WAVES", "PER-EXEC", "x", "WALL-CLOCK")
	for _, t := range e.Tests {
		scope := string(t.Scope)
		if scope == "" {
			scope = "Node"
		}
		mark := ""
		if t.AssumedDefaultDuration {
			mark = " *"
		}
		if t.Group != "" {
			mark += " [group " + t.Group + "]"
		}
		fmt.Fprintf(w, "%-32s %-6s %5d %12s %5d %14s%s\n", t.Name, scope, t.Waves,
			(time.Duration(t.ExecutionSeconds) * time.Second).String(), t.ExecutionsPerNode, human(t.Wall), mark)
	}
	fmt.Fprintf(w, "\nwall-clock  %s\n", human(e.Wall))
	if retries {
		fmt.Fprintf(w, "worst case  %s  (whole retry budget spent on every test)\n", human(e.WorstWall))
	}
	fmt.Fprintf(w, "node-hours  %.1f\n", e.NodeHours)
	if energy {
		fmt.Fprintf(w, "energy      %.1f kWh\n", e.KWh)
	}
	for _, t := range e.Tests {
		if t.Group != "" {
			fmt.Fprintf(w, "\n[group] members run at the same time; the totals count each group once, at its longest member.\n")
			break
		}
	}
	for _, t := range e.Tests {
		if t.AssumedDefaultDuration {
			fmt.Fprintf(w, "\n* no durationSeconds; assumed %ds. The runner's own default may differ.\n", plan.DefaultDurationSeconds)
			break
		}
	}
}

func human(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%.1f d", d.Hours()/24)
	}
	return d.String()
}

func printWaves(w io.Writer, e plan.Estimate) {
	for _, t := range e.Tests {
		fmt.Fprintf(w, "\n%s\n", t.Name)
		for i, wv := range t.Timeline {
			fmt.Fprintf(w, "  wave %-3d %10s -> %-10s %s\n", i+1, human(wv.Start), human(wv.End), strings.Join(wv.Nodes, ","))
		}
	}
}
