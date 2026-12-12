package verdict

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// A Manifest is a declared expected inventory: for each component, the
// inventory metric a runner reports (biosVersion, gpuVbiosVersions,
// nvmeFirmwareVersions, ...) and the set of values that are acceptable for it.
// One allowed value is an expected version; several are a rollout window.
//
// It exists because a firmware version is a LABEL, and a threshold cannot gate
// a label: thresholds compare as float64, so `biosVersion Equal 2.3` would
// compare a version as a decimal, and `2.3.4` would not parse at all. Rather
// than teach thresholds string comparison — which would change the meaning of
// every gate already written, for both dispatchers — ApplyManifest DERIVES a
// number per component, <metric>Conformant (1 or 0), plus the node-wide
// ManifestNonConformant count, and the ordinary threshold machinery gates
// those: `biosVersionConformant Equal 1`, `manifestNonConformant Equal 0`.
//
// The manifest holds the versions; neither the runner nor this package holds
// any. It is data a profile author owns — typically JSON in a ConfigMap — and
// ParseManifest reads it.
//
// Fail-closed, exactly as Evaluate is:
//
//   - a component whose metric the runner did not report derives NOTHING, so a
//     threshold on its Conformant figure fails as not reported, under every
//     applicability;
//   - a component the runner declared unmeasurable (n/a) derives an
//     unmeasurable Conformant figure, so Required fails closed and
//     RequiredIfMeasurable is honestly not evaluated;
//   - ManifestNonConformant is absent if any component is absent, and
//     unmeasurable if any is unmeasurable: a node-wide "0 non-conformant"
//     must never be built out of a component nobody looked at.
type Manifest struct {
	Components []ManifestComponent `json:"components"`
}

// ManifestComponent is one entry of a Manifest.
type ManifestComponent struct {
	// Metric is the inventory metric the comparison reads. Its value is one
	// version or a comma-separated list (one element per model or device);
	// EVERY element must be in Allowed. An element of the form <id>=<version>
	// (nvmeFirmwareRevisions is "nvme0=GDC7102Q,nvme1=GDC7102Q") is compared
	// by its version alone; see Versions.
	Metric string `json:"metric"`
	// Allowed is every acceptable value, compared exactly after trimming
	// whitespace. There is no pattern or range syntax: a version range needs an
	// ordering that differs per vendor, and a guessed one is a silent pass.
	Allowed []string `json:"allowed"`
}

const (
	// ManifestNonConformant is the number of manifest components whose
	// reported value fell outside the allowed set. Gate Equal 0.
	ManifestNonConformant = "manifestNonConformant"
	// ManifestDetail names the non-conformant components and what they
	// reported. Evidence for the human reading a failed gate; omitted when
	// everything conforms.
	ManifestDetail = "manifestDetail"
	// conformantSuffix forms a component's derived metric name.
	conformantSuffix = "Conformant"
)

// ConformanceMetric is the name ApplyManifest derives for a component reading
// metric: biosVersion -> biosVersionConformant.
func ConformanceMetric(metric string) string { return metric + conformantSuffix }

// ParseManifest decodes a manifest from JSON, strictly — an unknown field is
// an error, because a misspelt "alowed" would otherwise be a component with no
// allowed values — and validates it.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	if dec.More() {
		return Manifest{}, fmt.Errorf("manifest: trailing data after the JSON object")
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// Validate refuses a manifest that could only ever certify nothing or fail
// everything: no components, a component naming no valid metric, a component
// with no allowed value, a metric named twice, or a derived name that is not a
// valid metric name.
func (m Manifest) Validate() error {
	if len(m.Components) == 0 {
		return fmt.Errorf("manifest: no components; a manifest that declares nothing certifies nothing")
	}
	seen := map[string]bool{}
	for i, c := range m.Components {
		if err := contract.ValidateMetricName(c.Metric); err != nil {
			return fmt.Errorf("manifest: component %d: metric: %w", i, err)
		}
		if seen[c.Metric] {
			return fmt.Errorf("manifest: component %d: metric %q is declared twice", i, c.Metric)
		}
		seen[c.Metric] = true
		if err := contract.ValidateMetricName(ConformanceMetric(c.Metric)); err != nil {
			return fmt.Errorf("manifest: component %d: derived name: %w", i, err)
		}
		if len(c.Allowed) == 0 {
			return fmt.Errorf("manifest: component %d (%s): no allowed values", i, c.Metric)
		}
		for j, a := range c.Allowed {
			a = strings.TrimSpace(a)
			if a == "" || strings.ContainsAny(a, ",=") {
				return fmt.Errorf("manifest: component %d (%s): allowed[%d]=%q is empty or contains a comma or '=', "+
					"and could never match one element of a reported list", i, c.Metric, j, c.Allowed[j])
			}
			if strings.EqualFold(a, "n/a") {
				return fmt.Errorf("manifest: component %d (%s): allowed[%d] is the reserved unmeasurable value", i, c.Metric, j)
			}
		}
	}
	return nil
}

// ApplyManifest compares the runner's inventory metrics with the manifest and
// returns COPIES of metrics and unmeasurable with the derived conformance
// metrics added; the inputs are not modified. Pass the result to Evaluate.
//
// The comparison happens here, at verdict time, rather than in a runner, so
// that both dispatchers reach the same conformance from the same output and a
// manifest change needs no new runner image.
//
// If the runner itself reported a name this would derive, the two cannot both
// be right; the derived name is withheld from both maps (so a gate on it fails
// closed as not reported) and the error says so.
func ApplyManifest(m Manifest, metrics map[string]string, unmeasurable map[string]bool) (map[string]string, map[string]bool, error) {
	outM := make(map[string]string, len(metrics)+len(m.Components)+2)
	for k, v := range metrics {
		outM[k] = v
	}
	outU := make(map[string]bool, len(unmeasurable))
	for k, v := range unmeasurable {
		if v {
			outU[k] = true
		}
	}
	if err := m.Validate(); err != nil {
		return outM, outU, err
	}

	var collisions []string
	collides := func(name string) bool {
		_, inM := metrics[name]
		if inM || unmeasurable[name] {
			collisions = append(collisions, name)
			delete(outM, name)
			delete(outU, name)
			return true
		}
		return false
	}

	nonConformant := 0
	anyAbsent, anyUnmeasurable := false, false
	var detail []string
	for _, c := range m.Components {
		name := ConformanceMetric(c.Metric)
		if collides(name) {
			anyAbsent = true
			continue
		}
		raw, reported := metrics[c.Metric]
		switch {
		case unmeasurable[c.Metric] && reported:
			// Contradictory runner output: no conformance can be drawn.
			anyAbsent = true
			continue
		case unmeasurable[c.Metric]:
			outU[name] = true
			anyUnmeasurable = true
			continue
		case !reported:
			anyAbsent = true
			continue
		}
		if bad := outsideAllowed(raw, c.Allowed); len(bad) > 0 {
			outM[name] = "0"
			nonConformant++
			detail = append(detail, fmt.Sprintf("%s: %s not in [%s]", c.Metric, strings.Join(bad, ","), strings.Join(trimAll(c.Allowed), " ")))
		} else {
			outM[name] = "1"
		}
	}

	if !collides(ManifestNonConformant) {
		switch {
		case anyAbsent:
			// Withheld: a gate on the node-wide count fails as not reported.
		case anyUnmeasurable:
			outU[ManifestNonConformant] = true
		default:
			outM[ManifestNonConformant] = strconv.Itoa(nonConformant)
		}
	}
	if !collides(ManifestDetail) && len(detail) > 0 {
		outM[ManifestDetail] = strings.Join(detail, "; ")
	}

	if len(collisions) > 0 {
		sort.Strings(collisions)
		return outM, outU, fmt.Errorf("manifest: the runner itself reported %s, which the manifest derives; "+
			"withheld so a gate on it fails closed", strings.Join(collisions, ", "))
	}
	return outM, outU, nil
}

// Versions splits a reported inventory value into its versions: comma-
// separated elements, trimmed, empties dropped, and an <id>=<version> element
// reduced to its version. Order and duplicates are kept. It is exported so a
// fleet comparison reads a value exactly as the manifest does.
func Versions(raw string) []string {
	var out []string
	for _, v := range strings.Split(raw, ",") {
		if _, after, ok := strings.Cut(v, "="); ok {
			v = after
		}
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// outsideAllowed returns the versions in a reported value that are not
// allowed, distinct and in order. An empty report is itself outside: it names
// no version.
func outsideAllowed(raw string, allowed []string) []string {
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[strings.TrimSpace(a)] = true
	}
	vs := Versions(raw)
	if len(vs) == 0 {
		return []string{fmt.Sprintf("%q", raw)}
	}
	var bad []string
	seen := map[string]bool{}
	for _, v := range vs {
		if !ok[v] && !seen[v] {
			seen[v] = true
			bad = append(bad, v)
		}
	}
	return bad
}

func trimAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.TrimSpace(s)
	}
	return out
}
