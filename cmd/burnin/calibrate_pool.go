package main

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/compare"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

// calibNode is one node's replicate runs.
type calibNode struct {
	Name string
	Side *compare.Side
}

// calibData is the measurements one calibration draws on: the runs of every
// node of ONE hardware model.
//
// Pooled per model because a threshold describes a part, not a machine. But a
// pool is only as good as its members: one node with a flaky link would drag
// the band down until it passed itself, so a node whose median sits far from
// its peers' is reported and left out of that metric's band (see observe).
type calibData struct {
	Model  string
	Nodes  []*calibNode
	Runs   int
	Digest string
	// Notes say how a model was chosen from a fingerprint naming several
	// accelerator classes; calibrate prints them.
	Notes []string
}

// acceleratorClasses lists the distinct accelerator= tokens of a
// fingerprint, in the order they first appear. A fingerprint names one token
// per device, so a node with four GPUs and a CPU's integrated GPU recorded
// beside them (runs from before #1133) names two classes.
func acceleratorClasses(fp string) []string {
	var out []string
	seen := map[string]bool{}
	for _, tok := range strings.Fields(fp) {
		if c, ok := strings.CutPrefix(tok, "accelerator="); ok && c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// vendorOfDeviceName maps the device name a runner reports (gpuName) to the
// vendor word a fingerprint's accelerator token starts with, or "".
func vendorOfDeviceName(name string) string {
	u := strings.ToUpper(name)
	switch {
	case strings.Contains(u, "NVIDIA"):
		return "nvidia"
	case strings.Contains(u, "AMD") || strings.Contains(u, "INSTINCT") || strings.Contains(u, "RADEON"):
		return "amd"
	case strings.Contains(u, "INTEL"):
		return "intel"
	}
	return ""
}

// nodeModel names the hardware model one node's runs were calibrated on. With
// one accelerator class in the fingerprint that is the class. With several,
// the fingerprint alone cannot say, so the tests' own reports decide: the
// vendor of every gpuName they reported must match exactly one class. Anything
// else returns "" and the classes, and the caller refuses rather than guess;
// a model taken from the wrong device names the wrong catalog entry.
func nodeModel(fp string, envs []*contract.Envelope) (model string, classes []string) {
	classes = acceleratorClasses(fp)
	switch len(classes) {
	case 0:
		return "unknown", nil
	case 1:
		return classes[0], classes
	}
	vendors := map[string]bool{}
	for _, e := range envs {
		for _, r := range e.Results {
			if n := r.Metrics["gpuName"]; n != "" {
				vendors[vendorOfDeviceName(n)] = true
			}
		}
	}
	if len(vendors) != 1 || vendors[""] {
		return "", classes
	}
	for v := range vendors {
		for _, c := range classes {
			if strings.HasPrefix(c, v+":") {
				if model != "" {
					return "", classes
				}
				model = c
			}
		}
	}
	return model, classes
}

// newCalibData groups the envelopes by node and keeps the nodes of one model.
// With several models present it refuses unless model picks one, naming each
// model's nodes: a pooled threshold across two parts fits neither.
func newCalibData(set *envelopeSet, model string) (*calibData, error) {
	byNode := map[string][]*contract.Envelope{}
	for _, e := range set.Envs {
		node := e.Run.Name
		for n := range e.Fingerprint {
			node = n
		}
		byNode[node] = append(byNode[node], e)
	}
	var names []string
	for n := range byNode {
		names = append(names, n)
	}
	sort.Strings(names)

	models := map[string][]*calibNode{}
	notes := map[string]string{}
	for _, n := range names {
		side, err := compare.Collect(byNode[n])
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", n, err)
		}
		for _, f := range side.RunFingerprints {
			if d := compare.DifferingFields(side.Fingerprint, f); len(d) > 0 {
				return nil, fmt.Errorf("node %s: the runs do not share one fingerprint (differ in %v); calibrate runs of one configuration", n, d)
			}
		}
		if side.Node == "" {
			side.Node = n
		}
		m, classes := nodeModel(side.Fingerprint, byNode[n])
		switch {
		case m == "" && model != "" && slices.Contains(classes, model):
			m = model
			notes[n] = fmt.Sprintf("node %s: the fingerprint names %s; --model picked %s", n, strings.Join(classes, ", "), m)
		case m == "" && model != "":
			// Listed under its classes, which never equal one --model.
			m = strings.Join(classes, "+")
		case m == "":
			return nil, fmt.Errorf("node %s: the fingerprint names %d accelerator classes (%s) and the results do not show which one the tests ran on; pick one with --model",
				n, len(classes), strings.Join(classes, ", "))
		case len(classes) > 1:
			notes[n] = fmt.Sprintf("node %s: the fingerprint names %s; the tests reported %s devices, so the model is %s",
				n, strings.Join(classes, ", "), strings.SplitN(m, ":", 2)[0], m)
		}
		models[m] = append(models[m], &calibNode{Name: n, Side: side})
	}

	var all []string
	for m, ns := range models {
		var nn []string
		for _, n := range ns {
			nn = append(nn, n.Name)
		}
		all = append(all, fmt.Sprintf("%s (%s)", m, strings.Join(nn, ", ")))
	}
	sort.Strings(all)
	switch {
	case model != "":
		if _, ok := models[model]; !ok {
			return nil, fmt.Errorf("no node of model %q; the inputs hold: %s", model, strings.Join(all, "; "))
		}
	case len(models) == 1:
		for m := range models {
			model = m
		}
	default:
		return nil, fmt.Errorf("the inputs span %d hardware models, and one profile is calibrated per model; pick one with --model: %s", len(models), strings.Join(all, "; "))
	}
	d := &calibData{Model: model, Nodes: models[model], Digest: set.Digest}
	for _, n := range d.Nodes {
		if note, ok := notes[n.Name]; ok {
			d.Notes = append(d.Notes, note)
		}
	}
	for _, n := range d.Nodes {
		d.Runs += len(n.Side.Runs)
	}
	return d, nil
}

// nodeOutlier is a node left out of one metric's band.
type nodeOutlier struct {
	Node       string
	Key        string
	Median     float64
	PoolMedian float64
}

// observe returns one metric's values across the pool. all holds every run's
// value; pooled holds those that may shape a band, which leaves out a node
// whose median is more than k scaled MADs (and more than margin of the median)
// from the other nodes' medians. Fewer than three nodes carry no such
// judgement, so then pooled is all.
func (d *calibData) observe(key string, k, margin float64) (pooled, all []float64, out []nodeOutlier) {
	type nm struct {
		name string
		vals []float64
		med  float64
	}
	var ns []nm
	for _, n := range d.Nodes {
		if o := n.Side.Metrics[key]; o != nil && len(o.Values) > 0 {
			ns = append(ns, nm{n.Name, o.Values, stats.Median(o.Values)})
			all = append(all, o.Values...)
		}
	}
	if len(ns) < 3 {
		return all, all, nil
	}
	meds := make([]float64, len(ns))
	for i, n := range ns {
		meds[i] = n.med
	}
	centre := stats.Median(meds)
	spread := math.Max(k*stats.MADToSigma*stats.MAD(meds), margin*math.Abs(centre))
	for _, n := range ns {
		if math.Abs(n.med-centre) > spread {
			out = append(out, nodeOutlier{Node: n.name, Key: key, Median: n.med, PoolMedian: centre})
			continue
		}
		pooled = append(pooled, n.vals...)
	}
	return pooled, all, out
}

// keys lists every metric key any node reported.
func (d *calibData) keys() []string {
	seen := map[string]bool{}
	for _, n := range d.Nodes {
		for k := range n.Side.Metrics {
			seen[k] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (d *calibData) nodeNames() []string {
	out := make([]string, len(d.Nodes))
	for i, n := range d.Nodes {
		out[i] = n.Name
	}
	return out
}
