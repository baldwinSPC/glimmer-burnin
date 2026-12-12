package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/sink"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// validate checks doc against the subset of JSON Schema Generate emits: type,
// format date-time, const, enum, required, properties, items, a schema-valued
// additionalProperties, and local $ref into $defs. It is intentionally not a
// general validator; an unsupported keyword fails the test rather than being
// ignored, so the generator cannot start emitting something nobody checks.
func validate(root, schema map[string]any, doc any, path string) []string {
	if ref, ok := schema["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/$defs/")
		return validate(root, root["$defs"].(map[string]any)[name].(map[string]any), doc, path)
	}
	var errs []string
	for k := range schema {
		switch k {
		case "type", "format", "const", "enum", "required", "properties", "items",
			"additionalProperties", "$schema", "$id", "title", "description", "$defs", "pattern":
		default:
			return []string{path + ": validator does not support keyword " + k}
		}
	}
	if c, ok := schema["const"]; ok && doc != c {
		errs = append(errs, fmt.Sprintf("%s: want const %v, got %v", path, c, doc))
	}
	if e, ok := schema["enum"].([]any); ok {
		found := false
		for _, v := range e {
			found = found || v == doc
		}
		if !found {
			errs = append(errs, fmt.Sprintf("%s: %v not in enum", path, doc))
		}
	}
	switch schema["type"] {
	case "string":
		s, ok := doc.(string)
		if !ok {
			return append(errs, path+": not a string")
		}
		if p, ok := schema["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(s) {
			errs = append(errs, fmt.Sprintf("%s: %q does not match %s", path, s, p))
		}
		if schema["format"] == "date-time" {
			if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
				errs = append(errs, path+": not a date-time: "+s)
			}
		}
	case "boolean":
		if _, ok := doc.(bool); !ok {
			errs = append(errs, path+": not a boolean")
		}
	case "integer":
		f, ok := doc.(float64)
		if !ok || f != float64(int64(f)) {
			errs = append(errs, path+": not an integer")
		}
	case "array":
		a, ok := doc.([]any)
		if !ok {
			return append(errs, path+": not an array")
		}
		for i, v := range a {
			errs = append(errs, validate(root, schema["items"].(map[string]any), v, fmt.Sprintf("%s[%d]", path, i))...)
		}
	case "object":
		o, ok := doc.(map[string]any)
		if !ok {
			return append(errs, path+": not an object")
		}
		if req, ok := schema["required"].([]any); ok {
			for _, r := range req {
				if _, present := o[r.(string)]; !present {
					errs = append(errs, path+": missing required "+r.(string))
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, v := range o {
			if p, known := props[k]; known {
				errs = append(errs, validate(root, p.(map[string]any), v, path+"."+k)...)
			} else if ap, ok := schema["additionalProperties"].(map[string]any); ok {
				errs = append(errs, validate(root, ap, v, path+"."+k)...)
			}
			// Unknown property with no additionalProperties schema: allowed.
		}
	}
	return errs
}

func loadSchema(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", OutPath))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func check(t *testing.T, schema map[string]any, name string, raw []byte) {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	for _, e := range validate(schema, schema, doc, "$") {
		t.Errorf("%s: %s", name, e)
	}
}

func TestValidatorRejects(t *testing.T) {
	s := loadSchema(t)
	for name, doc := range map[string]string{
		"missing deliveryId": `{"version":"burnin.glimmer.ai/v1alpha1","reason":"Checkpoint","sentAt":"2026-01-01T00:00:00Z","run":{"namespace":"a","name":"b","uid":"c"},"phase":"Running","baseline":false,"summary":{"passed":0,"failed":0,"errored":0,"skipped":0}}`,
		"wrong type":         `{"version":"burnin.glimmer.ai/v1alpha1","deliveryId":1}`,
		"bad schemaVersion":  `{"version":"burnin.glimmer.ai/v1alpha1","schemaVersion":"1","deliveryId":"d","reason":"Checkpoint","sentAt":"2026-01-01T00:00:00Z","run":{"namespace":"a","name":"b","uid":"c"},"phase":"Running","baseline":false,"summary":{"passed":0,"failed":0,"errored":0,"skipped":0}}`,
	} {
		var d any
		_ = json.Unmarshal([]byte(doc), &d)
		if len(validate(s, s, d, "$")) == 0 {
			t.Errorf("%s: validator accepted an invalid envelope", name)
		}
	}
}

// Envelopes the operator builds, one per reason plus a second checkpoint, must
// satisfy the schema generated from the same types.
func TestBuiltEnvelopesMatchSchema(t *testing.T) {
	s := loadSchema(t)
	started := metav1.NewTime(time.Unix(1750000000, 0))
	run := &burninv1alpha1.BurnInRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "r", UID: "schema-fixture-uid"},
		Spec:       burninv1alpha1.BurnInRunSpec{ProfileRef: "p"},
		Status: burninv1alpha1.BurnInRunStatus{
			Phase: burninv1alpha1.RunRunning,
			Results: []burninv1alpha1.TestResult{{
				Name: "t", Kind: "compute-smoke", Phase: burninv1alpha1.RunRunning,
				StartedAt: &started, Metrics: map[string]string{"a": "1", "b": "2"},
				Violations: []burninv1alpha1.Violation{{Metric: "m", Cause: "Measurement", Kind: "Below"}},
			}},
		},
	}
	now := time.Unix(1750000100, 0)
	build := func(reason contract.Reason, key string) *contract.Envelope {
		return sink.EnvelopeFor(run, "p", reason, key, now, &contract.ClusterRef{Name: "c"}, false,
			&contract.Progress{PlannedExecutions: 1, Nodes: []string{"n1"}})
	}
	envs := []*contract.Envelope{
		build(contract.ReasonPhaseChanged, "Running"),
		build(contract.ReasonTestCompleted, "t"),
		build(contract.ReasonCheckpoint, "1"),
	}
	run.Status.Results[0].Metrics["b"] = "3"
	envs = append(envs, build(contract.ReasonCheckpoint, "2"))
	for i, e := range envs {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		check(t, s, fmt.Sprintf("built[%d]", i), raw)
	}
}

// Every JSON envelope in the docs is a fixture too.
func TestDocumentedEnvelopesMatchSchema(t *testing.T) {
	s := loadSchema(t)
	md, err := os.ReadFile(filepath.Join("..", "..", "docs", "sinks.md"))
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```json\n(.*?)```").FindAllSubmatch(md, -1)
	n := 0
	for i, b := range blocks {
		if !strings.Contains(string(b[1]), `"deliveryId"`) || !strings.HasPrefix(strings.TrimSpace(string(b[1])), "{") {
			continue
		}
		n++
		check(t, s, fmt.Sprintf("docs/sinks.md block %d", i), b[1])
	}
	if n == 0 {
		t.Fatal("found no envelope in docs/sinks.md to validate")
	}
}

// testdata/envelopes/<tag>.json were produced by each release's own
// pkg/contract types. Every one must satisfy today's schema and decode with the
// current tolerant readers, which is what "additive within v1" promises.
func TestReleaseFixturesMatchSchemaAndDecode(t *testing.T) {
	s := loadSchema(t)
	files, _ := filepath.Glob(filepath.Join("..", "..", "testdata", "envelopes", "*.json"))
	if len(files) == 0 {
		t.Fatal("no release fixtures found in testdata/envelopes")
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(f)
		check(t, s, name, raw)
		var env contract.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err := env.Validate(); err != nil {
			t.Errorf("%s: current readers reject it: %v", name, err)
		}
	}
}
