package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/modelbaseline"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

const libraryUsage = `burnin library — the per-model baseline library

USAGE
  burnin library build --results-dir DIR [--results-dir DIR]... --library DIR [flags]
  burnin library crd --entry FILE [--namespace NS]

  Reads the finished runs in each SEALED results directory (burnin verify must
  pass on every one) and writes what this hardware model measures, across
  every node and run given, as the next revision of one library entry:

      LIBRARY/<model key>/rNNNN.json

  The key is the model signature: GPU model and count, and the CPU model,
  driver version and runner tag where known. The GPU model, count and driver
  come from the runs' own gpuName, deviceCount and driverVersion; a flag ASSERTS
  a field, and a run that reports something else is refused, as is a set of
  runs covering two models. Each metric records its values, median, MAD, mean,
  SD and 5th/95th percentiles; it is enforceable from 5 values.

  Every source envelope's SHA-256 is recorded, with a digest over them all. A
  build whose inputs match an existing revision writes nothing. A revision is
  never overwritten.

  A baseline is NOT a verdict: it is the reference a threshold is derived from.
  A threshold reads it with fromBaseline, resolved once when the plan is
  pinned: in a cluster from a BurnInBaseline, on bare metal from
  burnin run --baseline-library DIR.

  crd prints a BurnInBaseline (JSON, for kubectl apply -f -) holding the entry
  file's exact bytes and their SHA-256, named by the entry's key. The operator
  refuses one whose bytes, key, revision or digests disagree.

FLAGS
  --results-dir      a sealed results directory (repeatable)
  --library          the library root, e.g. baselines/
  --gpu-model, --gpu-count, --cpu-model, --driver-version, --runner-tag
                     assert a signature field
`

const outliersUsage = `burnin outliers — judge each node against its peers

USAGE
  burnin outliers --results-dir DIR [--results-dir DIR]... --metric TEST/METRIC [flags]

  A fleet-relative gate. Nodes are grouped by hardware model; within a group,
  a node is an OUTLIER when its robust z-score

      z = (value - median) / max(1.4826 * MAD, min-rel-scale * |median|)

  is beyond --max-z on the bad side (--tail). Median and MAD tolerate up to
  half a group being bad, so one slow node cannot hide itself by dragging the
  reference. Give the runs of ONE campaign: nodes measured together, under one
  profile. A fleet gate is evidence about a node relative to its siblings; an
  absolute threshold still decides acceptance on its own.

  A node that did not report the metric is MISSING and fails; one whose runner
  declared it n/a is NOT_EVALUATED. A group with fewer than --min-peers usable
  values cannot be judged: INSUFFICIENT_PEERS, never a pass.

FLAGS
  --results-dir      a sealed results directory (repeatable)
  --metric           test/metric, as burnin compare names it (repeatable)
  --tail             Low, High or Both (default: from the metric registry —
                     a floor is Low, a ceiling or fault count High, else Both)
  --max-z            outlier bound in robust sigmas (default 3.5)
  --min-peers        least usable values a group needs (default 5, at least 3)
  --min-rel-scale    least scale, as a fraction of the median (default 0.02)
  --gpu-model, --gpu-count, --cpu-model, --driver-version, --runner-tag
                     assert a signature field
  --json             print the findings as JSON

EXIT
  0  every node was judged and none is an outlier
  1  a node is an OUTLIER or MISSING
  3  could not judge: bad input, or a group with too few peers
`

func signatureFlags(fs *flag.FlagSet, s *modelbaseline.Signature) {
	fs.StringVar(&s.GPUModel, "gpu-model", "", "assert the GPU model")
	fs.IntVar(&s.GPUCount, "gpu-count", 0, "assert the GPU count")
	fs.StringVar(&s.CPUModel, "cpu-model", "", "assert the CPU model")
	fs.StringVar(&s.DriverVersion, "driver-version", "", "assert the driver version")
	fs.StringVar(&s.RunnerTag, "runner-tag", "", "assert the runner tag")
}

// loadSealedInputs reads every envelope under each directory, refusing any
// directory that is not sealed and intact: a baseline is evidence, and
// evidence that cannot show it is unchanged is not.
func loadSealedInputs(dirs []string) ([]modelbaseline.Input, error) {
	var out []modelbaseline.Input
	for _, d := range dirs {
		problems, err := verifyDir(d)
		if err != nil {
			return nil, err
		}
		if len(problems) > 0 {
			return nil, fmt.Errorf("%s is not sealed and intact (%s); run burnin verify", d, strings.Join(problems, "; "))
		}
		root := d
		if fi, err := os.Stat(filepath.Join(d, "envelopes")); err == nil && fi.IsDir() {
			root = filepath.Join(d, "envelopes")
		}
		err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || filepath.Ext(p) != ".json" {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out = append(out, modelbaseline.Input{Name: p, Data: data})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func runLibrary(args []string) error {
	if len(args) > 0 && args[0] == "crd" {
		return runLibraryCRD(args[1:])
	}
	if len(args) == 0 || args[0] != "build" {
		fmt.Fprint(os.Stderr, libraryUsage)
		return exitWith(exitError, fmt.Errorf("library: the subcommands are build and crd"))
	}
	fs := flag.NewFlagSet("library build", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, libraryUsage) }
	var dirs multiFlag
	var lib string
	var sig modelbaseline.Signature
	fs.Var(&dirs, "results-dir", "a sealed results directory (repeatable)")
	fs.StringVar(&lib, "library", "", "the library root")
	signatureFlags(fs, &sig)
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if len(dirs) == 0 || lib == "" {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--results-dir and --library are required"))
	}
	inputs, err := loadSealedInputs(dirs)
	if err != nil {
		return exitWith(exitError, err)
	}
	e, err := modelbaseline.Build(inputs, modelbaseline.Options{Signature: sig, Producer: cliProducer(), Now: time.Now()})
	if err != nil {
		return exitWith(exitError, err)
	}
	path, err := modelbaseline.Write(lib, e)
	if errors.Is(err, modelbaseline.ErrUnchanged) {
		fmt.Printf("unchanged: %s was built from the same %d envelope(s)\n", path, len(e.Sources))
		return nil
	}
	if err != nil {
		return exitWith(exitError, err)
	}
	enforceable := 0
	for _, m := range e.Metrics {
		if m.Enforceable {
			enforceable++
		}
	}
	fmt.Printf("%s: revision %d of %s from %d envelope(s), %d metric(s), %d enforceable (need %d values each)\n",
		path, e.Revision, e.Key, len(e.Sources), len(e.Metrics), enforceable, compare.MinReplicates)
	return nil
}

// defaultTail reads the bad side off the registry, the same way compare does.
func defaultTail(metric string) verdict.Tail {
	switch compare.DirectionOf(metric) {
	case compare.HigherIsBetter:
		return verdict.TailLow
	case compare.LowerIsBetter:
		return verdict.TailHigh
	}
	return verdict.TailBoth
}

func runOutliers(args []string) error {
	fs := flag.NewFlagSet("outliers", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, outliersUsage) }
	var dirs, metrics multiFlag
	var tail string
	var g verdict.FleetGate
	var sig modelbaseline.Signature
	var asJSON bool
	fs.Var(&dirs, "results-dir", "a sealed results directory (repeatable)")
	fs.Var(&metrics, "metric", "test/metric (repeatable)")
	fs.StringVar(&tail, "tail", "", "Low, High or Both")
	fs.Float64Var(&g.MaxRobustZ, "max-z", verdict.DefaultMaxRobustZ, "outlier bound in robust sigmas")
	fs.IntVar(&g.MinPeers, "min-peers", verdict.DefaultMinPeers, "least usable values a group needs")
	fs.Float64Var(&g.MinRelScale, "min-rel-scale", verdict.DefaultMinRelScale, "least scale as a fraction of the median")
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	signatureFlags(fs, &sig)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if len(dirs) == 0 || len(metrics) == 0 {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--results-dir and --metric are required"))
	}
	inputs, err := loadSealedInputs(dirs)
	if err != nil {
		return exitWith(exitError, err)
	}
	var envs []*contract.Envelope
	for _, in := range inputs {
		env, err := modelbaseline.DecodeEnvelope(in.Data)
		if err != nil {
			return exitWith(exitError, fmt.Errorf("%s is not an envelope: %w", in.Name, err))
		}
		envs = append(envs, env)
	}

	var all []verdict.FleetFinding
	for _, key := range metrics {
		if !strings.Contains(key, "/") {
			return exitWith(exitError, fmt.Errorf("--metric %q: want test/metric", key))
		}
		pvs, err := modelbaseline.FleetValues(envs, key, sig)
		if err != nil {
			return exitWith(exitError, err)
		}
		gate := g
		gate.Metric = key[strings.IndexByte(key, '/')+1:]
		if i := strings.IndexByte(gate.Metric, '['); i >= 0 {
			gate.Metric = gate.Metric[:i]
		}
		gate.Tail = verdict.Tail(tail)
		if tail == "" {
			gate.Tail = defaultTail(gate.Metric)
		}
		found, err := verdict.EvaluateFleet(gate, pvs)
		if err != nil {
			return exitWith(exitError, err)
		}
		for i := range found {
			found[i].Metric = key
		}
		all = append(all, found...)
	}

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(all); err != nil {
			return exitWith(exitError, err)
		}
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "METRIC\tGROUP\tNODE\tOUTCOME\tREASON")
		for _, f := range all {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", f.Metric, f.Group, f.Node, f.Outcome, f.Reason)
		}
		if err := tw.Flush(); err != nil {
			return fmt.Errorf("writing the outlier table: %w", err)
		}
	}
	failed, unjudged := 0, 0
	for _, f := range all {
		switch {
		case f.Outcome.Failed():
			failed++
		case f.Outcome == verdict.FleetInsufficientPeers:
			unjudged++
		}
	}
	if failed > 0 {
		return exitWith(exitFail, fmt.Errorf("%d node finding(s) failed the fleet gate", failed))
	}
	if unjudged > 0 {
		return exitWith(exitError, fmt.Errorf("%d node finding(s) had too few peers to judge", unjudged))
	}
	return nil
}

func runLibraryCRD(args []string) error {
	fs := flag.NewFlagSet("library crd", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, libraryUsage) }
	var entry, ns string
	fs.StringVar(&entry, "entry", "", "a library entry file")
	fs.StringVar(&ns, "namespace", "", "the namespace the runs that read it are in")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if entry == "" {
		fs.Usage()
		return exitWith(exitError, fmt.Errorf("--entry is required"))
	}
	data, err := os.ReadFile(entry)
	if err != nil {
		return exitWith(exitError, err)
	}
	b, err := api.NewBurnInBaseline(ns, data)
	if err != nil {
		return exitWith(exitError, fmt.Errorf("%s: %w", entry, err))
	}
	out, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return exitWith(exitError, err)
	}
	fmt.Println(string(out))
	return nil
}
