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

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/history"
)

const historyUsage = `burnin history — keep envelopes, and ask how the fleet is trending

USAGE
  burnin history ingest    --store DIR PATH...
  burnin history query     --store DIR [filters] [--outcomes] [--json]
  burnin history dashboard --store DIR --out FILE [--since T] [--until T]
  burnin history <node>    --store DIR [query flags]      same as query --node <node>

  The store is a directory of append-only JSON Lines files, one per month, plus
  an index. There is no server: ingest appends, query and dashboard read.
  Copy, rsync or archive the directory as it is. One writer at a time.

INGEST
  PATH is an envelope file (one envelope, an array, or JSON Lines) or a
  directory searched for *.json and *.jsonl (a results directory is read from its
  envelopes/ subdirectory, since run.json beside it is not an envelope). A file that is JSON but not an
  envelope fails the whole ingest and stores nothing. Re-ingesting is safe:
  deliveries are deduplicated by deliveryId.

QUERY
  Prints numeric metric readings from FINISHED runs, oldest first.
  --node, --model, --metric, --test   exact-match filters
  --since, --until                     RFC 3339 or YYYY-MM-DD, [since, until)
  --outcomes                           per-node run outcomes instead of metrics
  --json                               JSON Lines output

  A Pair or Group test reports one set of metrics for several nodes; the
  reading is listed under each node it covered. A node's model is the
  fingerprint-probe's acceleratorModels metric when the run has one, else the
  model= (else accelerator=) token of its fingerprint entry, else "unknown".

DASHBOARD
  Writes one self-contained HTML page: pass rate by model, median time to
  accept, repeat offenders and outliers. No scripts, no network. "-" is stdout.
`

func runHistory(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(os.Stderr, historyUsage)
		if len(args) == 0 {
			return exitWith(exitError, errors.New("history: a subcommand is required"))
		}
		return nil
	}
	switch args[0] {
	default:
		// `burnin history <node>` is `query --node <node>`.
		if !strings.HasPrefix(args[0], "-") {
			return runHistoryQuery(append([]string{"--node", args[0]}, args[1:]...))
		}
	case "ingest":
		return runHistoryIngest(args[1:])
	case "query":
		return runHistoryQuery(args[1:])
	case "dashboard":
		return runHistoryDashboard(args[1:])
	}
	fmt.Fprint(os.Stderr, historyUsage)
	return exitWith(exitError, fmt.Errorf("history: unknown option %q", args[0]))
}

func historyFlags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("history "+name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, historyUsage) }
	store := fs.String("store", "", "history store directory")
	return fs, store
}

func runHistoryIngest(args []string) error {
	fs, store := historyFlags("ingest")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if *store == "" || fs.NArg() == 0 {
		return exitWith(exitError, errors.New("--store and at least one PATH are required"))
	}
	var envs []*contract.Envelope
	for _, p := range fs.Args() {
		got, err := loadForIngest(p)
		if err != nil {
			return exitWith(exitError, err)
		}
		envs = append(envs, got...)
	}
	if len(envs) == 0 {
		return exitWith(exitError, errors.New("no envelopes found"))
	}
	res, err := history.Open(*store).Append(envs)
	if err != nil {
		return exitWith(exitError, err)
	}
	fmt.Printf("ingested %d envelope(s), %d already present\n", res.Added, res.Duplicates)
	return nil
}

func loadForIngest(path string) ([]*contract.Envelope, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var out []*contract.Envelope
	read := func(p string) error {
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		envs, err := history.Decode(data)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, envs...)
		return nil
	}
	if !info.IsDir() {
		return out, read(path)
	}
	if sub := filepath.Join(path, "envelopes"); isDir(sub) {
		path = sub
	}
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ext := strings.ToLower(filepath.Ext(p)); !d.IsDir() && (ext == ".json" || ext == ".jsonl") {
			return read(p)
		}
		return nil
	})
	return out, err
}

func parseWhen(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q: want RFC 3339 or YYYY-MM-DD", s)
	}
	return t, nil
}

// loadHistory reads and derives, so query and dashboard share one reading of
// the store.
func loadHistory(store string, since, until time.Time) ([]history.Point, []history.NodeRun, error) {
	var envs []*contract.Envelope
	err := history.Open(store).Scan(since, until, func(e *contract.Envelope) error {
		envs = append(envs, e)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	p, r := history.Derive(envs)
	return p, r, nil
}

func runHistoryQuery(args []string) error {
	fs, store := historyFlags("query")
	var f history.Filter
	var since, until string
	var outcomes, asJSON bool
	fs.StringVar(&f.Node, "node", "", "")
	fs.StringVar(&f.Model, "model", "", "")
	fs.StringVar(&f.Metric, "metric", "", "")
	fs.StringVar(&f.Test, "test", "", "")
	fs.StringVar(&since, "since", "", "")
	fs.StringVar(&until, "until", "", "")
	fs.BoolVar(&outcomes, "outcomes", false, "")
	fs.BoolVar(&asJSON, "json", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if *store == "" {
		return exitWith(exitError, errors.New("--store is required"))
	}
	var err error
	if f.Since, err = parseWhen(since); err != nil {
		return exitWith(exitError, fmt.Errorf("--since %w", err))
	}
	if f.Until, err = parseWhen(until); err != nil {
		return exitWith(exitError, fmt.Errorf("--until %w", err))
	}
	points, runs, err := loadHistory(*store, f.Since, f.Until)
	if err != nil {
		return exitWith(exitError, err)
	}

	enc := json.NewEncoder(os.Stdout)
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	if outcomes {
		rs := f.NodeRuns(runs)
		for _, r := range rs {
			if asJSON {
				_ = enc.Encode(r)
				continue
			}
			note := ""
			if r.Baseline {
				note = "baseline"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Time.Format(time.RFC3339), r.Node, orUnknown(r.Model), r.Outcome, r.Run, note)
		}
		if !asJSON {
			return tw.Flush()
		}
		return nil
	}
	for _, p := range f.Points(points) {
		if asJSON {
			_ = enc.Encode(p)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%g %s\n", p.Time.Format(time.RFC3339), p.Node, orUnknown(p.Model), p.Test, p.Metric, p.Value, p.Unit)
	}
	if !asJSON {
		return tw.Flush()
	}
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return history.UnknownModel
	}
	return s
}

func runHistoryDashboard(args []string) error {
	fs, store := historyFlags("dashboard")
	var out, since, until string
	fs.StringVar(&out, "out", "", "")
	fs.StringVar(&since, "since", "", "")
	fs.StringVar(&until, "until", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if *store == "" || out == "" {
		return exitWith(exitError, errors.New("--store and --out are required"))
	}
	var f history.Filter
	var err error
	if f.Since, err = parseWhen(since); err != nil {
		return exitWith(exitError, fmt.Errorf("--since %w", err))
	}
	if f.Until, err = parseWhen(until); err != nil {
		return exitWith(exitError, fmt.Errorf("--until %w", err))
	}
	points, runs, err := loadHistory(*store, f.Since, f.Until)
	if err != nil {
		return exitWith(exitError, err)
	}
	fleet := history.Summarise(f.Points(points), f.NodeRuns(runs))
	if out == "-" {
		return history.Dashboard(os.Stdout, fleet, time.Now())
	}
	w, err := os.Create(out)
	if err != nil {
		return exitWith(exitError, err)
	}
	if err := history.Dashboard(w, fleet, time.Now()); err != nil {
		_ = w.Close() // the dashboard error being returned is the one that matters
		return exitWith(exitError, err)
	}
	return w.Close()
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
