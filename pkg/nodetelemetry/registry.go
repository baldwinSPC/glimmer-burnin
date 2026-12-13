// Package nodetelemetry is the one node-telemetry sampler every soak shares:
// one field set, one versioned record format and one set of window aggregates
// the verdict reads (#949).
//
// Before it, each GPU soak runner sampled its own GPUs and nothing else, and
// the Go soaks and every other subsystem kept no series under load. A combined
// or thermal-cycling soak has several runners at once and needs ONE time base,
// so the sampler lives here, outside every runner, and each runner's window is
// a slice of the same stream.
//
// This file is the extension point. A source adds its fields and its collector
// in its OWN file, with an init that calls RegisterField and RegisterCollector,
// so parallel work on different sources never edits the same lines. The window
// aggregate each field publishes is a contract metric and is registered in
// pkg/contract (metrics_node*.go); TestFieldMetricsAreRegistered holds the two
// in step.
//
// NO Kubernetes dependency, and none may be added: the node agent, the
// fault-watch pod and `burnin run` all embed this package.
package nodetelemetry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// SchemaVersion is the version of the node-telemetry.jsonl record format and
// field set. It is bumped when a field changes meaning or a record changes
// shape; ADDING a field does not bump it, because a reader keys values by name
// and ignores names it does not know. docs/node-telemetry.md is its spec.
const SchemaVersion = 2

// SchemaName is the header's schema value.
const SchemaName = "glimmer.node-telemetry"

// Kind says how a field's values relate across samples.
type Kind string

const (
	// Gauge is a level read now: a temperature, a frequency, a power.
	Gauge Kind = "gauge"
	// Counter is a running count the kernel or driver keeps (EDAC ce_count,
	// thermal_throttle core_throttle_count, RAPL energy_uj). Only its increase
	// inside a window means anything; its absolute value includes every boot
	// hour before the test.
	Counter Kind = "counter"
)

// Fold says how a field's samples inside one test window fold into the ONE
// number the verdict sees. It mirrors pkg/contract.Aggregation for the metric
// the field publishes.
type Fold string

const (
	// FoldMax is the highest reading of any instance in the window
	// (temperatures). It publishes a contract metric aggregated Max.
	FoldMax Fold = "Max"
	// FoldMin is the lowest reading of any instance (a frequency floor). It
	// publishes a contract metric aggregated Min.
	FoldMin Fold = "Min"
	// FoldIncrease is a Counter's increase over the window, summed over
	// instances. A decrease is a counter reset (a driver reload), and only the
	// increase after it is counted. It publishes a contract metric aggregated
	// Sum.
	FoldIncrease Fold = "Increase"
	// FoldNone records the field in the series and publishes no aggregate.
	FoldNone Fold = ""
)

// Field is one entry in the field set.
type Field struct {
	// Name is the key in a record, dotted by source: "cpu.packageTempC". It
	// ends in its unit the way contract metric names do.
	Name string
	// Source is the Collector.Name() that writes it.
	Source string
	Kind   Kind
	// Instance names the label a value is per, "package", "mc", "nvme",
	// "netdev", "device" — or "" for a node-wide value. A record keys a
	// per-instance value as Name[Instance=id], the same shape compare uses
	// for a soak's per-device series.
	Instance string
	// Fold is how the verdict folds it; FoldNone for series-only fields.
	Fold Fold
	// Metric is the contract metric the window aggregate is published as.
	// Required when Fold is set, empty otherwise.
	Metric string
	// Help says what the reading is and where it comes from.
	Help string
}

// Env is where a collector reads from. A test points the roots at a fake tree
// (internal/simdevice builds one); production leaves them empty.
type Env struct {
	SysfsRoot string // default /sys
	ProcRoot  string // default /proc
	DevRoot   string // default /dev
}

// Sysfs, Proc and Dev return the effective roots.
func (e Env) Sysfs() string { return def(e.SysfsRoot, "/sys") }
func (e Env) Proc() string  { return def(e.ProcRoot, "/proc") }
func (e Env) Dev() string   { return def(e.DevRoot, "/dev") }

func def(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// Collector reads one source. Collect is called once per sample, from one
// goroutine at a time, and must return within the sampling interval; a slow
// read belongs behind a cache the collector owns.
//
// It reports every field it is responsible for exactly one way per instance:
// Set with a value it actually read, Absent when the source does not exist on
// this node by design (no NVMe drive, no EDAC driver, a sensor the part does
// not have: once, with instance "", when no instance exists at all), or Unread
// when the source exists and the read failed (permission denied, a parse
// error, a driver that stopped answering). The two are kept apart (#1133):
// absent-by-design is n/a, which only a RequiredIfMeasurable gate may set
// aside, and a failed read is a gap no gate may set aside. Writing a zero for
// a value that was not read is the defect this package exists to end: a zero
// temperature passes every ceiling.
type Collector interface {
	// Name is the source name, the prefix of its fields.
	Name() string
	// Collect reads the source once into s.
	Collect(ctx context.Context, env Env, s *Sample)
}

var (
	mu         sync.RWMutex
	fields     = map[string]Field{}
	collectors = map[string]Collector{}
	nameRE     = regexp.MustCompile(`^[a-z][a-z0-9]*\.[a-z][A-Za-z0-9]*$`)
)

// RegisterField adds a field to the set. It panics on a duplicate or a
// malformed entry: registration happens in init, so a mistake fails every
// test binary rather than a sample at 3 a.m.
func RegisterField(f Field) {
	if err := f.validate(); err != nil {
		panic("nodetelemetry: " + err.Error())
	}
	mu.Lock()
	defer mu.Unlock()
	if _, dup := fields[f.Name]; dup {
		panic("nodetelemetry: field registered twice: " + f.Name)
	}
	fields[f.Name] = f
}

func (f Field) validate() error {
	if !nameRE.MatchString(f.Name) {
		return fmt.Errorf("field %q: want source.camelCaseName", f.Name)
	}
	if f.Source == "" || !strings.HasPrefix(f.Name, f.Source+".") {
		return fmt.Errorf("field %q: name must start with its source %q", f.Name, f.Source)
	}
	if f.Kind != Gauge && f.Kind != Counter {
		return fmt.Errorf("field %q: kind %q", f.Name, f.Kind)
	}
	switch f.Fold {
	case FoldNone:
		if f.Metric != "" {
			return fmt.Errorf("field %q: a metric needs a window", f.Name)
		}
	case FoldIncrease:
		if f.Kind != Counter {
			return fmt.Errorf("field %q: Increase is for counters", f.Name)
		}
	case FoldMax, FoldMin:
		if f.Kind != Gauge {
			return fmt.Errorf("field %q: Max/Min is for gauges", f.Name)
		}
	default:
		return fmt.Errorf("field %q: window %q", f.Name, f.Fold)
	}
	if f.Fold != FoldNone && f.Metric == "" {
		return fmt.Errorf("field %q: window %s needs a metric", f.Name, f.Fold)
	}
	if f.Help == "" {
		return fmt.Errorf("field %q: no help", f.Name)
	}
	return nil
}

// RegisterCollector adds a source. It panics on a duplicate name.
func RegisterCollector(c Collector) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := collectors[c.Name()]; dup {
		panic("nodetelemetry: collector registered twice: " + c.Name())
	}
	collectors[c.Name()] = c
}

// Fields returns the field set, sorted by name.
func Fields() []Field {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Field, 0, len(fields))
	for _, f := range fields {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// LookupField returns a registered field.
func LookupField(name string) (Field, bool) {
	mu.RLock()
	defer mu.RUnlock()
	f, ok := fields[name]
	return f, ok
}

// Collectors returns every registered collector, sorted by name.
func Collectors() []Collector {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Collector, 0, len(collectors))
	for _, c := range collectors {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// Sample is what collectors write one reading into.
type Sample struct {
	// Values maps a key (Name or Name[Instance=id]) to the value read.
	Values map[string]float64
	// Unreadable maps a key to why its read failed. Its keys never appear in
	// Values for the same sample.
	Unreadable map[string]string
	// NotApplicable maps a key whose source does not exist on this node, by
	// design, to why. Its keys appear in neither Values nor Unreadable.
	NotApplicable map[string]string
}

// NewSample returns an empty sample.
func NewSample() *Sample {
	return &Sample{Values: map[string]float64{}, Unreadable: map[string]string{}, NotApplicable: map[string]string{}}
}

// Key is the record key for a field's instance: the bare name when id is
// empty, otherwise name[label=id].
func Key(field, id string) string {
	if id == "" {
		return field
	}
	f, _ := LookupField(field)
	label := f.Instance
	if label == "" {
		label = "id"
	}
	return field + "[" + label + "=" + id + "]"
}

// Set records a value read for one instance of a field (id "" for a
// node-wide field). A NaN or infinite value is recorded as unreadable: it is
// not a reading.
func (s *Sample) Set(field, id string, v float64) {
	k := Key(field, id)
	if v != v || v > 1e300 || v < -1e300 {
		s.Unreadable[k] = "not a finite number"
		delete(s.Values, k)
		return
	}
	s.Values[k] = v
	delete(s.Unreadable, k)
	delete(s.NotApplicable, k)
}

// Unread records that one instance of a field (or, with id "", the whole
// field) exists and could not be read, and why. It outranks Absent.
func (s *Sample) Unread(field, id, reason string) {
	k := Key(field, id)
	if _, ok := s.Values[k]; ok {
		return
	}
	s.Unreadable[k] = reason
	delete(s.NotApplicable, k)
}

// Absent records that one instance of a field (or, with id "", the whole
// field) does not exist on this node by design, and why: not a failed read.
func (s *Sample) Absent(field, id, reason string) {
	k := Key(field, id)
	if _, ok := s.Values[k]; ok {
		return
	}
	if _, ok := s.Unreadable[k]; ok {
		return
	}
	s.NotApplicable[k] = reason
}

// unreadErr records a read error: Absent when the file does not exist (the
// part has no such sensor), Unread for anything else.
func (s *Sample) unreadErr(field, id, path string, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		s.Absent(field, id, why(path, err))
		return
	}
	s.Unread(field, id, why(path, err))
}

// FieldOf returns the field name of a record key.
func FieldOf(key string) string {
	for i := 0; i < len(key); i++ {
		if key[i] == '[' {
			return key[:i]
		}
	}
	return key
}
