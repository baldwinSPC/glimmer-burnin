package modelbaseline

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"

	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// ErrUnchanged is returned by Write when an existing revision was built from
// exactly the same inputs. Writing it again would add a revision that says
// nothing new.
var ErrUnchanged = errors.New("an existing revision was built from the same inputs")

var revisionFile = regexp.MustCompile(`^r(\d{4,})\.json$`)

// Revisions lists the revision files for a key under dir, oldest first. A
// missing directory is an empty library, not an error.
func Revisions(dir, key string) ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(dir, key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type rev struct {
		n    int
		path string
	}
	var revs []rev
	for _, e := range ents {
		m := revisionFile.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		revs = append(revs, rev{n, filepath.Join(dir, key, e.Name())})
	}
	sort.Slice(revs, func(a, b int) bool { return revs[a].n < revs[b].n })
	out := make([]string, len(revs))
	for i, r := range revs {
		out[i] = r.path
	}
	return out, nil
}

// Load reads one entry file and refuses it unless Check passes.
func Load(path string) (*Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	e, err := DecodeEntry(data)
	if err != nil {
		return nil, fmt.Errorf("%s is not a usable baseline: %w", path, err)
	}
	if m := revisionFile.FindStringSubmatch(filepath.Base(path)); m != nil {
		if n, _ := strconv.Atoi(m[1]); n != e.Revision {
			return nil, fmt.Errorf("%s says revision %d; a renamed revision is not the one that was written", path, e.Revision)
		}
	}
	return e, nil
}

// Latest loads the newest revision for a signature, or returns nil when the
// library has none.
func Latest(dir string, sig Signature) (*Entry, string, error) {
	revs, err := Revisions(dir, sig.Key())
	if err != nil || len(revs) == 0 {
		return nil, "", err
	}
	p := revs[len(revs)-1]
	e, err := Load(p)
	return e, p, err
}

// Write stores e as the next revision of its key under dir and returns the
// path. It sets e.Revision. It never overwrites a file; if any existing
// revision has e's InputDigest it writes nothing and returns that revision's
// path with ErrUnchanged.
func Write(dir string, e *Entry) (string, error) {
	if e.Revision == 0 {
		e.Revision = 1 // provisional, so Check can run before numbering
	}
	if err := e.Check(); err != nil {
		return "", err
	}
	revs, err := Revisions(dir, e.Key)
	if err != nil {
		return "", err
	}
	next := 1
	for _, p := range revs {
		prev, err := Load(p)
		if err != nil {
			return "", err
		}
		if prev.InputDigest == e.InputDigest {
			return p, ErrUnchanged
		}
		if prev.Revision >= next {
			next = prev.Revision + 1
		}
	}
	e.Revision = next
	data, err := Marshal(e)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dir, e.Key), 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, e.Key, fmt.Sprintf("r%04d.json", next))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()       // the write error being returned is the one that matters
		_ = os.Remove(path) // best-effort: a partial revision must not be left behind
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path) // best-effort: a partial revision must not be left behind
		return "", err
	}
	return path, nil
}

// FleetValues gathers one metric from one run's envelopes into the input of
// verdict.EvaluateFleet, grouping nodes by their signature key so a mixed fleet
// is never judged across models. key is a compare.Key ("test/metric", with the
// variant suffix for a variant cell).
//
// The caller asserts that the envelopes are ONE run, or one campaign of
// single-node runs under one profile: a fleet gate compares nodes measured
// together, and nothing in an envelope can prove two separate runs were.
//
// A node whose result for the test is absent is reported with an empty value,
// so the gate fails it closed; a test that ended Error or Skipped likewise
// measured nothing. A node without a GPU model in its evidence is grouped
// under assert.GPUModel when set, else refused.
func FleetValues(envs []*contract.Envelope, key string, assert Signature) ([]verdict.PeerValue, error) {
	test, metric := key[:indexOrLen(key, '/')], metricOf(key)
	var out []verdict.PeerValue
	seen := map[string]bool{}
	for _, env := range envs {
		if !Usable(env) {
			continue
		}
		for node, results := range NodeResults(env) {
			if seen[node] {
				return nil, fmt.Errorf("node %s appears in more than one run; a fleet gate takes one value per node", node)
			}
			seen[node] = true
			ev, err := Evidence(env, node, results)
			if err != nil {
				return nil, err
			}
			sig, err := Merge(assert, ev, "node "+node)
			if err != nil {
				return nil, err
			}
			if sig.GPUModel == "" {
				return nil, fmt.Errorf("node %s reports no gpuName; assert the model so it is not grouped with the wrong peers", node)
			}
			pv := verdict.PeerValue{Node: node, Group: sig.Key()}
			for _, r := range results {
				if r.Name != test || compare.Key(r, metric) != key {
					continue
				}
				if r.Phase == "Error" || r.Phase == "Skipped" {
					break
				}
				for _, u := range r.Unmeasurable {
					if u == metric {
						pv.Unmeasurable = true
					}
				}
				pv.Value = r.Metrics[metric]
			}
			out = append(out, pv)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no finished run with a node-scoped result")
	}
	return out, nil
}

func indexOrLen(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return len(s)
}
