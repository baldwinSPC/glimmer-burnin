// Package history is a local, append-only store of delivery envelopes and the
// queries a fleet needs over them: how a node's numbers move, which model's
// hardware is passing, which nodes keep failing.
//
// It exists because the operator's own memory is short. BurnInRun objects age
// out, the ConfigMap sink is capped, and the Prometheus gauges reset when the
// manager restarts. An envelope is already portable, self-describing evidence
// (see pkg/contract), so the cheapest durable history is the envelopes
// themselves, kept.
//
// The store is a directory, not a server:
//
//	<dir>/data/2026-03.jsonl   one envelope per line, partitioned by the month
//	                           of its sentAt (UTC)
//	<dir>/index.jsonl          one line per stored envelope: deliveryId, month
//
// JSON Lines rather than SQLite because no pure-Go SQLite driver is on
// hack/licenses-allowed.txt's graph, and a cgo one would break the static
// builds the CLI ships as. The files are append-only, greppable, and safe to
// copy, rsync or put under object-store lifecycle rules.
//
// One writer at a time. Two concurrent ingests could both miss each other's
// entries and store a delivery twice; readers deduplicate by deliveryId, so the
// consequence is wasted bytes and never a double count.
package history

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

const (
	dataDir   = "data"
	indexFile = "index.jsonl"
	monthFmt  = "2006-01"
)

// Store is a directory of partitioned envelope files.
type Store struct {
	dir string
}

// Open returns a store rooted at dir. The directory is created on first write,
// not here, so a typo in a query's --store does not conjure an empty store that
// then answers "no history" as though it had looked.
func Open(dir string) *Store { return &Store{dir: dir} }

type indexEntry struct {
	DeliveryID string    `json:"deliveryId"`
	SentAt     time.Time `json:"sentAt"`
	Month      string    `json:"month"`
}

// Decode reads one envelope, a JSON array of them, or JSON Lines, and refuses
// unknown fields. A document from a NEWER operator must fail loudly rather than
// be stored with the field that mattered silently dropped: stored history is
// read years later, by a tool that cannot ask what was lost.
func Decode(data []byte) ([]*contract.Envelope, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("empty document")
	}
	var out []*contract.Envelope
	if trimmed[0] == '[' {
		var list []*contract.Envelope
		if err := strict(trimmed, &list); err != nil {
			return nil, err
		}
		for i, e := range list {
			if e == nil {
				return nil, fmt.Errorf("entry %d is null", i)
			}
		}
		out = list
	} else {
		// A stream of values covers both a single envelope and JSON Lines.
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		for {
			var e contract.Envelope
			err := dec.Decode(&e)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("not a burn-in envelope: %w", err)
			}
			out = append(out, &e)
		}
	}
	for i, e := range out {
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("envelope %d: %w", i, err)
		}
	}
	return out, nil
}

func strict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("not a burn-in envelope: %w", err)
	}
	return nil
}

// AppendResult says what an Append did.
type AppendResult struct {
	Added      int
	Duplicates int
}

// Append stores every envelope whose deliveryId is not already present. Nothing
// is stored if any envelope is invalid.
func (s *Store) Append(envs []*contract.Envelope) (AppendResult, error) {
	var res AppendResult
	for i, e := range envs {
		if err := e.Validate(); err != nil {
			return res, fmt.Errorf("envelope %d: %w", i, err)
		}
	}
	seen, err := s.indexed()
	if err != nil {
		return res, err
	}
	byMonth := map[string][]byte{}
	var idx []byte
	for _, e := range envs {
		if seen[e.DeliveryID] {
			res.Duplicates++
			continue
		}
		seen[e.DeliveryID] = true
		month := e.SentAt.UTC().Format(monthFmt)
		line, err := json.Marshal(e)
		if err != nil {
			return res, err
		}
		byMonth[month] = append(append(byMonth[month], line...), '\n')
		il, _ := json.Marshal(indexEntry{DeliveryID: e.DeliveryID, SentAt: e.SentAt.UTC(), Month: month})
		idx = append(append(idx, il...), '\n')
		res.Added++
	}
	if res.Added == 0 {
		return res, nil
	}
	if err := os.MkdirAll(filepath.Join(s.dir, dataDir), 0o755); err != nil {
		return res, err
	}
	// Data before index: a crash between them leaves an envelope the index does
	// not know, which a re-ingest stores again and readers deduplicate. The
	// other order would leave an index entry for an envelope that is not there,
	// and a re-ingest would then skip it forever.
	months := make([]string, 0, len(byMonth))
	for m := range byMonth {
		months = append(months, m)
	}
	sort.Strings(months)
	for _, m := range months {
		if err := appendFile(filepath.Join(s.dir, dataDir, m+".jsonl"), byMonth[m]); err != nil {
			return res, err
		}
	}
	return res, appendFile(filepath.Join(s.dir, indexFile), idx)
}

func appendFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close() // the write error being returned is the one that matters
		return err
	}
	return f.Close()
}

func (s *Store) indexed() (map[string]bool, error) {
	seen := map[string]bool{}
	err := readLines(filepath.Join(s.dir, indexFile), func(line []byte, n int) error {
		var e indexEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return fmt.Errorf("%s line %d: %w", indexFile, n, err)
		}
		seen[e.DeliveryID] = true
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return seen, nil
	}
	return seen, err
}

// Scan calls fn for every stored envelope sent in [since, until), oldest
// partition first, each deliveryId once. A zero bound is open. Whole months
// outside the range are never opened.
func (s *Store) Scan(since, until time.Time, fn func(*contract.Envelope) error) error {
	entries, err := os.ReadDir(filepath.Join(s.dir, dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: no history store here (run `burnin history ingest` first)", s.dir)
	}
	if err != nil {
		return err
	}
	var months []string
	for _, e := range entries {
		if m, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok {
			if _, err := time.Parse(monthFmt, m); err == nil {
				months = append(months, m)
			}
		}
	}
	sort.Strings(months)
	seen := map[string]bool{}
	for _, m := range months {
		start, _ := time.Parse(monthFmt, m)
		if !until.IsZero() && !start.Before(until) {
			continue
		}
		if !since.IsZero() && !start.AddDate(0, 1, 0).After(since) {
			continue
		}
		path := filepath.Join(s.dir, dataDir, m+".jsonl")
		err := readLines(path, func(line []byte, n int) error {
			var e contract.Envelope
			if err := strict(line, &e); err != nil {
				return fmt.Errorf("%s line %d: %w", path, n, err)
			}
			if seen[e.DeliveryID] {
				return nil
			}
			seen[e.DeliveryID] = true
			if !since.IsZero() && e.SentAt.Before(since) || !until.IsZero() && !e.SentAt.Before(until) {
				return nil
			}
			return fn(&e)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func readLines(path string, fn func(line []byte, n int) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read-only
	r := bufio.NewReaderSize(f, 1<<20)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if ferr := fn(line, n); ferr != nil {
				return ferr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
