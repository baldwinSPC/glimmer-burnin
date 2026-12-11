// Package modelbaseline is the per-model baseline library (#699): what a
// hardware MODEL measures, across every node of that model a set of sealed
// results covers, with the provenance needed to re-derive it.
//
// It differs from pkg/compare's Baseline, which is ONE node's replicate runs
// and answers "has this node changed?". An Entry here answers "what does this
// model normally measure?", and is keyed by a Signature — GPU model and count,
// and, where given, CPU model, driver version and runner tag — so a fleet of
// mixed hardware never pools two models into one distribution.
//
// An Entry is a versioned file. Library.Write stores it as
// DIR/<signature key>/rNNNN.json and never overwrites: a new build of the same
// signature is the next revision, and a build whose inputs are byte-identical
// to an existing revision's is refused as already present. Each entry carries
// the SHA-256 of every envelope it was built from and a digest over those, so a
// reader can check the file against the sealed results it claims to summarise.
//
// Like pkg/compare, a baseline is NOT a verdict. It is the reference a later
// threshold may be derived from; thresholds still decide Pass and Fail.
//
// The package has no Kubernetes dependency (hack/invariants asserts it), so the
// operator and the bare-metal CLI build and read the same files.
package modelbaseline

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

// Schema versions the entry file.
const Schema = "burnin.glimmer.ai/model-baseline/v1"

// Signature is the hardware model an entry describes. GPUModel is required;
// every other field narrows the key when set and is left out of it when not.
type Signature struct {
	GPUModel      string `json:"gpuModel"`
	GPUCount      int    `json:"gpuCount,omitempty"`
	CPUModel      string `json:"cpuModel,omitempty"`
	DriverVersion string `json:"driverVersion,omitempty"`
	RunnerTag     string `json:"runnerTag,omitempty"`
}

var unsafeKey = regexp.MustCompile(`[^a-z0-9.]+`)

func slug(s string) string {
	return strings.Trim(unsafeKey.ReplaceAllString(strings.ToLower(strings.TrimSpace(s)), "-"), "-.")
}

// Key is the signature as one string that is safe as a directory name and as a
// Kubernetes object name, such as "nvidia-rtx-pro-6000-blackwell-x8--driver-580.82.09".
// A slug never holds "--", so the separator is unambiguous. Two signatures with the
// same key are the same model for every purpose in this package.
func (s Signature) Key() string {
	parts := []string{slug(s.GPUModel)}
	if s.GPUCount > 0 {
		parts[0] += "-x" + strconv.Itoa(s.GPUCount)
	}
	for _, f := range []struct{ name, v string }{
		{"cpu", s.CPUModel}, {"driver", s.DriverVersion}, {"runner", s.RunnerTag},
	} {
		if v := slug(f.v); v != "" {
			parts = append(parts, f.name+"-"+v)
		}
	}
	return strings.Join(parts, "--")
}

// Source is one envelope an entry was built from.
type Source struct {
	// Name is where the envelope was read, relative to whatever the builder
	// was given. Provenance only; the digest is what identifies it.
	Name   string   `json:"name"`
	SHA256 string   `json:"sha256"`
	RunUID string   `json:"runUid"`
	Nodes  []string `json:"nodes"`
}

// Distribution is one metric's values across every node-run of the model.
type Distribution struct {
	Test   string    `json:"test"`
	Kind   string    `json:"kind"`
	Metric string    `json:"metric"`
	Values []float64 `json:"values"`
	N      int       `json:"n"`
	// Nodes is how many distinct nodes contributed. Five runs of one node and
	// one run of five nodes are different evidence about a model.
	Nodes  int      `json:"nodes"`
	Median float64  `json:"median"`
	MAD    float64  `json:"mad"`
	Mean   float64  `json:"mean"`
	SD     *float64 `json:"sd,omitempty"`
	P05    float64  `json:"p05"`
	P95    float64  `json:"p95"`
	// Enforceable is false below compare.MinReplicates values: fewer says
	// nothing reliable about spread, and a threshold derived from it would be
	// a guess with a decimal point.
	Enforceable bool `json:"enforceable"`
}

// Entry is one revision of one model's baseline.
type Entry struct {
	Schema      string             `json:"schema"`
	Key         string             `json:"key"`
	Signature   Signature          `json:"signature"`
	Revision    int                `json:"revision"`
	GeneratedAt time.Time          `json:"generatedAt"`
	Producer    *contract.Producer `json:"producer,omitempty"`
	// InputDigest is SHA-256 over the sorted source digests, one per line. It
	// is independent of read order and of where the files lived.
	InputDigest string                  `json:"inputDigest"`
	Sources     []Source                `json:"sources"`
	Metrics     map[string]Distribution `json:"metrics"`
}

// Input is one envelope file's raw bytes. The bytes, not a decoded value, are
// what is hashed, so the digest matches `sha256sum` and the run's SHA256SUMS.
type Input struct {
	Name string
	Data []byte
}

// Options controls Build.
type Options struct {
	// Signature fields set here are ASSERTED: a field the envelopes also
	// report must agree, and one they do not report is taken from here. Use it
	// for what no runner prints today (CPU model, runner tag) and never to
	// relabel hardware.
	Signature Signature
	Producer  *contract.Producer
	Now       time.Time
}

// DecodeEnvelope decodes one envelope strictly: an unknown field means the file
// is not what it claims to be, and a baseline built from a misread file is
// worse than none.
func DecodeEnvelope(data []byte) (*contract.Envelope, error) {
	var env contract.Envelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return nil, err
	}
	return &env, nil
}

// Usable reports whether an envelope is the final word on a run: a terminal
// RunPhaseChanged. Checkpoints and per-test deliveries repeat what the final
// envelope says and would count each node-run more than once.
func Usable(env *contract.Envelope) bool {
	if env.Reason != contract.ReasonPhaseChanged {
		return false
	}
	switch env.Phase {
	case "Passed", "Failed", "Error", "Cancelled", "Skipped":
		return true
	}
	return false
}

// NodeResults returns the results attributable to exactly one node, keyed by
// node. A Pair or Group result is about a link or a collective, not a part, and
// is left out; so is a result that names several nodes or, in an envelope
// covering several nodes, none.
func NodeResults(env *contract.Envelope) map[string][]contract.TestResult {
	out := map[string][]contract.TestResult{}
	var only string
	if len(env.Fingerprint) == 1 {
		for n := range env.Fingerprint {
			only = n
		}
	}
	for _, r := range env.Results {
		if r.Kind == "" || (r.Scope != "" && r.Scope != "Node") {
			continue
		}
		node := only
		switch len(r.Nodes) {
		case 0:
		case 1:
			node = r.Nodes[0]
		default:
			node = ""
		}
		if node != "" {
			out[node] = append(out[node], r)
		}
	}
	return out
}

// Evidence is the signature a node's own results and fingerprint report:
// gpuName (or the nvidia.com/gpu.product label in the fingerprint), deviceCount
// (or devicesVisible), and driverVersion. Fields nothing reported stay empty.
// Two results disagreeing about one node is an error: one node is one model.
func Evidence(env *contract.Envelope, node string, results []contract.TestResult) (Signature, error) {
	ms := make([]map[string]string, len(results))
	for i, r := range results {
		ms[i] = r.Metrics
	}
	return NodeEvidence(node, env.Fingerprint[node], ms...)
}

// NodeEvidence is Evidence over plain metric maps, for a dispatcher whose
// results are not envelope results: the operator's run status, or
// pkg/localrun's. fingerprint is the node's fingerprint string.
func NodeEvidence(node, fingerprint string, metrics ...map[string]string) (Signature, error) {
	var s Signature
	set := func(field string, dst *string, v string) error {
		v = strings.TrimSpace(v)
		if v == "" || v == "n/a" {
			return nil
		}
		if *dst != "" && *dst != v {
			return fmt.Errorf("node %s reports %s as both %q and %q", node, field, *dst, v)
		}
		*dst = v
		return nil
	}
	var count, visible string
	for _, m := range metrics {
		for _, f := range []struct {
			metric string
			dst    *string
		}{{"gpuName", &s.GPUModel}, {"driverVersion", &s.DriverVersion}, {"deviceCount", &count}, {"devicesVisible", &visible}} {
			if err := set(f.metric, f.dst, m[f.metric]); err != nil {
				return s, err
			}
		}
	}
	if s.GPUModel == "" {
		if v := compare.FingerprintFields(fingerprint)["nvidia.com/gpu.product"]; v != "" {
			s.GPUModel = strings.ReplaceAll(v, "-", " ")
		}
	}
	if count == "" {
		count = visible
	}
	if count != "" {
		n, err := strconv.Atoi(count)
		if err != nil || n < 1 {
			return s, fmt.Errorf("node %s reports deviceCount %q, which is not a positive integer", node, count)
		}
		s.GPUCount = n
	}
	return s, nil
}

// Merge folds b into a field by field; a field both set and different is an
// error naming it. It is how an asserted signature meets reported evidence.
func Merge(a, b Signature, where string) (Signature, error) {
	str := func(field string, dst *string, v string) error {
		if v == "" {
			return nil
		}
		// Compared by slug: the gpuName metric says "NVIDIA H100 80GB HBM3" where
		// the node label says "NVIDIA-H100-80GB-HBM3", and those are one model.
		if *dst != "" && slug(*dst) != slug(v) {
			return fmt.Errorf("%s: %s is %q here and %q elsewhere; one library entry is one model, so build one per %s", where, field, v, *dst, field)
		}
		*dst = v
		return nil
	}
	for _, f := range []struct {
		name string
		dst  *string
		v    string
	}{{"gpuModel", &a.GPUModel, b.GPUModel}, {"cpuModel", &a.CPUModel, b.CPUModel}, {"driverVersion", &a.DriverVersion, b.DriverVersion}, {"runnerTag", &a.RunnerTag, b.RunnerTag}} {
		if err := str(f.name, f.dst, f.v); err != nil {
			return a, err
		}
	}
	if b.GPUCount != 0 {
		if a.GPUCount != 0 && a.GPUCount != b.GPUCount {
			return a, fmt.Errorf("%s: gpuCount is %d here and %d elsewhere; one library entry is one model, so build one per gpuCount", where, b.GPUCount, a.GPUCount)
		}
		a.GPUCount = b.GPUCount
	}
	return a, nil
}

// Build turns sealed envelopes into one library entry. Every node in every
// usable envelope must report the same signature, and must agree with what
// Options.Signature asserts; a GPU model nobody reported or asserted is
// refused, because an entry keyed by nothing would match every model.
//
// A test that ended Error or Skipped contributes nothing, exactly as in
// pkg/compare. Values that are not finite numbers, and metrics the registry
// marks as Evidence, are labels rather than quantities and are left out.
func Build(inputs []Input, o Options) (*Entry, error) {
	sig := o.Signature
	e := &Entry{Schema: Schema, Producer: o.Producer, GeneratedAt: o.Now.UTC(), Metrics: map[string]Distribution{}}
	type obs struct {
		kind   string
		values []float64
		nodes  map[string]bool
	}
	metrics := map[string]*obs{}
	seenDigest := map[string]string{}
	seenNodeRun := map[string]string{}
	for _, in := range inputs {
		sum := sha256.Sum256(in.Data)
		digest := hex.EncodeToString(sum[:])
		env, err := DecodeEnvelope(in.Data)
		if err != nil {
			return nil, fmt.Errorf("%s is not an envelope: %w", in.Name, err)
		}
		if !Usable(env) {
			continue
		}
		if prev, dup := seenDigest[digest]; dup {
			return nil, fmt.Errorf("%s and %s are the same envelope; counting a run twice halves its apparent spread", prev, in.Name)
		}
		seenDigest[digest] = in.Name
		byNode := NodeResults(env)
		src := Source{Name: in.Name, SHA256: digest, RunUID: env.Run.UID}
		for node, results := range byNode {
			if prev, dup := seenNodeRun[env.Run.UID+"\x00"+node]; dup && env.Run.UID != "" {
				return nil, fmt.Errorf("%s and %s both hold run %s of node %s (a copy, or a sanitised copy); counting a run twice halves its apparent spread", prev, in.Name, env.Run.UID, node)
			}
			seenNodeRun[env.Run.UID+"\x00"+node] = in.Name
			ev, err := Evidence(env, node, results)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", in.Name, err)
			}
			if sig, err = Merge(sig, ev, in.Name+" node "+node); err != nil {
				return nil, err
			}
			src.Nodes = append(src.Nodes, node)
			for _, r := range results {
				if r.Phase == "Error" || r.Phase == "Skipped" {
					continue
				}
				for metric, raw := range r.Metrics {
					if m, ok := contract.Lookup(metric); ok && m.ThresholdUse == contract.ThresholdUseEvidence {
						continue
					}
					v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
					if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
						continue
					}
					k := compare.Key(r, metric)
					ob := metrics[k]
					if ob == nil {
						ob = &obs{kind: r.Kind, nodes: map[string]bool{}}
						metrics[k] = ob
					}
					ob.values = append(ob.values, v)
					ob.nodes[node] = true
				}
			}
		}
		if len(src.Nodes) == 0 {
			continue
		}
		sort.Strings(src.Nodes)
		e.Sources = append(e.Sources, src)
	}
	if len(e.Sources) == 0 {
		return nil, errors.New("no finished run with a node-scoped result; there is nothing to build a baseline from")
	}
	if strings.TrimSpace(sig.GPUModel) == "" {
		return nil, errors.New("no envelope reports gpuName and none was asserted; an entry keyed by no model would match every model")
	}
	e.Signature, e.Key = sig, sig.Key()
	sort.Slice(e.Sources, func(a, b int) bool { return e.Sources[a].SHA256 < e.Sources[b].SHA256 })
	e.InputDigest = InputDigest(e.Sources)
	for k, ob := range metrics {
		e.Metrics[k] = distribution(k, ob.kind, ob.values, len(ob.nodes))
	}
	if len(e.Metrics) == 0 {
		return nil, errors.New("no numeric metric came from a clean node-scoped result; there is nothing to build a baseline from")
	}
	return e, nil
}

func distribution(key, kind string, values []float64, nodes int) Distribution {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	d := Distribution{
		Test: key[:strings.IndexByte(key, '/')], Kind: kind, Metric: metricOf(key),
		Values: sorted, N: len(sorted), Nodes: nodes,
		Median: stats.Median(sorted), MAD: stats.MAD(sorted), Mean: stats.Mean(sorted),
		P05: stats.Quantile7(sorted, 0.05), P95: stats.Quantile7(sorted, 0.95),
		Enforceable: len(sorted) >= compare.MinReplicates,
	}
	if sd, ok := stats.SampleSD(sorted); ok {
		d.SD = &sd
	}
	return d
}

// metricOf is the metric name in a compare.Key: after the first '/', before
// any variant suffix.
func metricOf(key string) string {
	m := key[strings.IndexByte(key, '/')+1:]
	if i := strings.IndexByte(m, '['); i >= 0 {
		m = m[:i]
	}
	return m
}

// InputDigest is SHA-256 over the sources' digests, sorted, one per line.
func InputDigest(sources []Source) string {
	ds := make([]string, len(sources))
	for i, s := range sources {
		ds[i] = s.SHA256
	}
	sort.Strings(ds)
	sum := sha256.Sum256([]byte(strings.Join(ds, "\n") + "\n"))
	return hex.EncodeToString(sum[:])
}

// Check reports whether an entry is internally consistent: the schema is known,
// the key is its signature's, and the input digest is its sources'. A file that
// fails is not a baseline, whatever it contains.
func (e *Entry) Check() error {
	switch {
	case e.Schema != Schema:
		return fmt.Errorf("schema %q is not %q", e.Schema, Schema)
	case strings.TrimSpace(e.Signature.GPUModel) == "":
		return errors.New("signature has no gpuModel")
	case e.Key != e.Signature.Key():
		return fmt.Errorf("key %q does not match its signature (%q)", e.Key, e.Signature.Key())
	case len(e.Sources) == 0:
		return errors.New("no sources: a baseline that cannot say what it was built from is not evidence")
	case e.InputDigest != InputDigest(e.Sources):
		return errors.New("inputDigest does not match the sources it lists")
	case e.Revision < 1:
		return errors.New("revision must be at least 1")
	}
	return nil
}
