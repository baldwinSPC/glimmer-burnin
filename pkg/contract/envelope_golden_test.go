package contract

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/envelope-v1.golden.json from goldenEnvelope")

const goldenPath = "testdata/envelope-v1.golden.json"

// goldenEnvelope is a v1 terminal envelope with every field the schema defines
// set, so the golden file is the whole wire shape of v1 in one document.
func goldenEnvelope() Envelope {
	at := func(s int64) *time.Time { t := time.Unix(1750000000+s, 0).UTC(); return &t }
	return Envelope{
		Version:               Version,
		SchemaVersion:         SchemaVersion,
		Baseline:              false,
		ProvisionalThresholds: true,
		DeliveryID:            NewDeliveryID("9f1c2f4e-0000-4000-8000-000000000001", ReasonPhaseChanged, "Cancelled"),
		Reason:                ReasonPhaseChanged,
		SentAt:                time.Unix(1750003600, 0).UTC(),
		Run:                   RunRef{Namespace: "burnin", Name: "acceptance-1", UID: "9f1c2f4e-0000-4000-8000-000000000001", Profile: "node-acceptance"},
		Producer:              &Producer{Name: "glimmer-burnin-operator", Version: "v1.0.0", Commit: "0123456789abcdef"},
		Cluster:               &ClusterRef{Name: "lab-a", UID: "c-1"},
		Phase:                 "Cancelled",
		CancelReason:          "operator requested",
		CheckpointSequence:    3,
		Sequence:              7,
		Fingerprint:           map[string]string{"gpuModel": "NVIDIA GB10"},
		Results: []TestResult{{
			Name: "soak", Kind: "thermal-soak", Scope: "Node", Phase: "Failed",
			Nodes: []string{"node-a"}, StartedAt: at(0), FinishedAt: at(3000),
			Metrics:      map[string]string{"gpuTempMaxC": "91"},
			Message:      "gpuTempMaxC 91 > 85",
			Violations:   []Violation{{Index: 0, Metric: "gpuTempMaxC", Cause: "Measurement", Kind: "Unsatisfied", Reason: "91 > 85", Provenance: "predicted"}},
			NotEvaluated: []NotEvaluated{{Metric: "eccUncorrected", Reason: "n/a on this part"}},
			Applied:      []AppliedGate{{Index: 0, Metric: "gpuTempMaxC", Comparison: "LessThanOrEqual", Value: "85", Provenance: "predicted"}},
			Unmeasurable: []string{"eccUncorrected"},
			Artifacts:    []ArtifactRef{{Name: "devlog.ndjson", MediaType: "application/x-ndjson", SizeBytes: 42, Digest: "sha256:00", ConfigMap: "cm", Key: "k", Dropped: "TooLarge"}},
			VariantAxes:  map[string]string{"precision": "fp4"},
			Segments:     &SegmentSummary{Completed: 2, Required: 3, SegmentSeconds: 1000, TruncatedAttempts: 1},
			RunnerImages: []string{"ghcr.io/example/runner@sha256:00"},
			ClaimAllocations: []ClaimAllocation{{
				Node: "node-a", Claim: "imex", Request: "channel", Driver: "compute-domain.nvidia.com", Pool: "node-a", Device: "channel-0",
			}},
		}},
		Summary:  Summary{Passed: 0, Failed: 1, Errored: 0, Skipped: 0},
		Progress: &Progress{PlannedExecutions: 1, Nodes: []string{"node-a"}, CurrentNodes: []string{"node-a"}},
		Stages: []StageResult{{
			Name: "mix", Node: "node-a", Phase: "Failed", Tests: []string{"soak"}, WindowSeconds: 3000,
			OverlapSeconds: 2900, OverlapStart: at(10), OverlapEnd: at(2910), FinishedAt: at(3000), Message: "member soak failed",
		}},
		PairMatrix: []PairMatrixSummary{{
			Test: "nccl-pairs", Rail: "rail0", Pattern: "Ring", Pairs: 1, Waves: 1, Settled: 1,
			SuspectNodes: []string{"node-b"}, SuspectLinks: []string{"node-a/node-b"},
			Nodes:  []PairMatrixNode{{Node: "node-b", FailedWith: []string{"node-a"}, PassedWith: []string{"node-c"}, Suspect: true}},
			Metric: "busBandwidthGBs", Links: []PairMatrixLink{{Server: "node-a", Client: "node-b", Phase: "Failed", Value: "12"}},
			WorstLink: "node-a/node-b", WorstValue: "12", BestValue: "40", SpreadPercent: "70",
			Artifact: &ArtifactRef{Name: "matrix.csv"},
		}},
	}
}

// The golden file is the v1 wire shape. A diff here is a change to what every
// consumer receives: an added field is fine within v1 (run with -update and
// review), anything else needs a new major (see SchemaVersion).
func TestEnvelopeV1Golden(t *testing.T) {
	env := goldenEnvelope()
	if err := env.Validate(); err != nil {
		t.Fatalf("golden envelope does not validate: %v", err)
	}
	got, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("%v (run go test ./pkg/contract -run TestEnvelopeV1Golden -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("v1 envelope wire shape changed; if it is additive, rerun with -update and review the diff\n--- got\n%s", got)
	}

	// The golden file decodes back to the same envelope through the reader
	// consumers are told to use.
	back, err := DecodeEnvelope(want)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*back, env) {
		t.Fatalf("golden does not round-trip:\n got %+v\nwant %+v", *back, env)
	}

	// Every field the type tree defines appears in the golden file, so a field
	// added to the envelope cannot skip the golden review.
	var doc any
	if err := json.Unmarshal(want, &doc); err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	collectKeys(doc, present)
	var missing []string
	for _, name := range jsonFieldNames(reflect.TypeOf(Envelope{}), map[reflect.Type]bool{}) {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("goldenEnvelope leaves these fields unset, so the golden file does not show them: %v", missing)
	}
}

// v1 is summary-only by decision of 2026-12-12. Deltas need a new major, so
// no field in the v1 type tree may be one.
func TestEnvelopeV1IsSummaryOnly(t *testing.T) {
	for _, name := range jsonFieldNames(reflect.TypeOf(Envelope{}), map[reflect.Type]bool{}) {
		if strings.EqualFold(name, "delta") || strings.HasPrefix(strings.ToLower(name), "delta") {
			t.Errorf("v1 envelope has field %q: deltas are deferred to a later schema major", name)
		}
	}
}

func collectKeys(v any, into map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			into[k] = true
			collectKeys(e, into)
		}
	case []any:
		for _, e := range x {
			collectKeys(e, into)
		}
	}
}

// jsonFieldNames lists the JSON property names of t's struct fields, through
// nested structs, slices and pointers. Map keys are data, not fields.
func jsonFieldNames(t reflect.Type, seen map[reflect.Type]bool) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == reflect.TypeOf(time.Time{}) || seen[t] {
		return nil
	}
	seen[t] = true
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out = append(out, name)
		out = append(out, jsonFieldNames(f.Type, seen)...)
	}
	return out
}
