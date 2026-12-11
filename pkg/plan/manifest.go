package plan

import (
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// WithManifest sets m on every test. One manifest describes the node, so it
// is pinned on each test rather than chosen per test: a test whose runner
// reports none of its components derives nothing from it.
func WithManifest(tests []Test, m *verdict.Manifest) {
	for i := range tests {
		tests[i].Manifest = m
	}
}

// ApplyManifest is the one place either dispatcher compares a parsed result
// with the test's pinned manifest, immediately after parsing and before any
// threshold, fold or record sees the result. The derived <metric>Conformant
// and manifestNonConformant are then ordinary metrics: gated, folded across
// segments, recorded and delivered like any other.
//
// A test with no manifest, or a result that reports none of the manifest's
// components, is returned unchanged, so a profile's other tests never carry
// conformance figures about hardware they did not read. The error is
// ApplyManifest's collision report; the result is still returned, with the
// colliding names withheld.
func ApplyManifest(t Test, r runner.Result) (runner.Result, error) {
	if t.Manifest == nil || !reportsAny(*t.Manifest, r) {
		return r, nil
	}
	metrics, unmeasurable, err := verdict.ApplyManifest(*t.Manifest, r.Metrics, r.Unmeasurable)
	r.Metrics, r.Unmeasurable = metrics, unmeasurable
	return r, err
}

func reportsAny(m verdict.Manifest, r runner.Result) bool {
	for _, c := range m.Components {
		if _, ok := r.Metrics[c.Metric]; ok || r.Unmeasurable[c.Metric] {
			return true
		}
	}
	return false
}
