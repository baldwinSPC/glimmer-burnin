package plan

import (
	"fmt"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// DefaultModelKey is the per-model manifest used for a model with no key of
// its own, and for a node with no catalogued accelerator.
const DefaultModelKey = "default"

// WithManifest sets m on every test. One manifest describes the node, so it
// is pinned on each test rather than chosen per test: a test whose runner
// reports none of its components derives nothing from it.
func WithManifest(tests []Test, m *verdict.Manifest) {
	for i := range tests {
		tests[i].Manifest = m
	}
}

// WithModelManifests pins per-model manifests on every test.
func WithModelManifests(tests []Test, byModel map[string]verdict.Manifest) {
	for i := range tests {
		tests[i].ManifestsByModel = byModel
	}
}

// ModelKey turns a catalog model name into the ConfigMap key that holds its
// manifest: every character outside [-._a-zA-Z0-9] becomes '-', which is the
// ConfigMap key alphabet. "NVIDIA H100 SXM5 80GB" -> "NVIDIA-H100-SXM5-80GB".
func ModelKey(model string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
			return r
		}
		return '-'
	}, strings.TrimSpace(model))
}

// ParseModelManifests reads a per-model ConfigMap's data: every key a model's
// manifest. Every value must parse; two keys naming one model after ModelKey
// are refused, since which one applies would be an accident of spelling.
func ParseModelManifests(data map[string]string) (map[string]verdict.Manifest, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("per-model manifest has no keys")
	}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]verdict.Manifest, len(data))
	for _, k := range keys {
		m, err := verdict.ParseManifest([]byte(data[k]))
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", k, err)
		}
		nk := ModelKey(k)
		if _, dup := out[nk]; dup {
			return nil, fmt.Errorf("keys %q and another both name model %q", k, nk)
		}
		out[nk] = m
	}
	return out, nil
}

// ApplyManifest is the one place either dispatcher compares a parsed result
// with the test's pinned manifest, immediately after parsing and before any
// threshold, fold or record sees the result. The derived <metric>Conformant
// and manifestNonConformant are then ordinary metrics: gated, folded across
// segments, recorded and delivered like any other.
//
// With per-model manifests the node's model is read from the result itself
// (acceleratorModels, fingerprint-probe's catalog names), so both dispatchers
// select alike and neither needs the node object.
//
// A test with no manifest, or a result that reports none of the manifest's
// components, is returned unchanged, so a profile's other tests never carry
// conformance figures about hardware they did not read. The error is
// ApplyManifest's collision report; the result is still returned, with the
// colliding names withheld.
func ApplyManifest(t Test, r runner.Result) (runner.Result, error) {
	m := t.Manifest
	if m == nil && len(t.ManifestsByModel) > 0 {
		if !reportsAnyOf(t.ManifestsByModel, r) {
			return r, nil
		}
		chosen, why := selectModelManifest(t.ManifestsByModel, r)
		if chosen == nil {
			// Nothing derived, so every conformance gate fails closed; the
			// detail is what a reader of that failure needs.
			r.Metrics = withMetric(r.Metrics, verdict.ManifestDetail, why)
			return r, nil
		}
		m = chosen
	}
	if m == nil || !reportsAny(*m, r) {
		return r, nil
	}
	metrics, unmeasurable, err := verdict.ApplyManifest(*m, r.Metrics, r.Unmeasurable)
	r.Metrics, r.Unmeasurable = metrics, unmeasurable
	return r, err
}

// selectModelManifest picks the node's manifest by its one catalogued model.
func selectModelManifest(byModel map[string]verdict.Manifest, r runner.Result) (*verdict.Manifest, string) {
	models := map[string]bool{}
	for _, v := range strings.Split(r.Metrics["acceleratorModels"], ",") {
		if v = strings.TrimSpace(v); v != "" && v != "unknown" {
			models[v] = true
		}
	}
	key := DefaultModelKey
	switch len(models) {
	case 0:
	case 1:
		for v := range models {
			key = ModelKey(v)
		}
	default:
		names := make([]string, 0, len(models))
		for v := range models {
			names = append(names, v)
		}
		sort.Strings(names)
		return nil, fmt.Sprintf("no manifest applied: the node holds more than one accelerator model (%s), "+
			"so which per-model manifest describes it cannot be chosen", strings.Join(names, ", "))
	}
	if m, ok := byModel[key]; ok {
		return &m, ""
	}
	if m, ok := byModel[DefaultModelKey]; ok {
		return &m, ""
	}
	return nil, fmt.Sprintf("no manifest applied: the per-model manifest has no key %q and no %q key", key, DefaultModelKey)
}

func reportsAny(m verdict.Manifest, r runner.Result) bool {
	for _, c := range m.Components {
		if _, ok := r.Metrics[c.Metric]; ok || r.Unmeasurable[c.Metric] {
			return true
		}
	}
	return false
}

func reportsAnyOf(byModel map[string]verdict.Manifest, r runner.Result) bool {
	for _, m := range byModel {
		if reportsAny(m, r) {
			return true
		}
	}
	return false
}

func withMetric(in map[string]string, k, v string) map[string]string {
	out := make(map[string]string, len(in)+1)
	for key, val := range in {
		out[key] = val
	}
	if _, reported := out[k]; !reported {
		out[k] = v
	}
	return out
}
