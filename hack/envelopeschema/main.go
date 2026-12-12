// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command envelopeschema writes the JSON Schema for contract.Envelope.
//
// Run it from the repository root:
//
//	go run ./hack/envelopeschema
//
// The schema is derived by reflecting on the Go types, so it cannot describe a
// field the code does not have. TestSchemaIsCurrent is the drift guard: a stale
// committed copy fails CI with instructions to run this.
//
// The schema deliberately does not set additionalProperties to false. Within a
// version the envelope only grows, and a reader must ignore what it does not
// recognise; a schema that forbade extras would tell consumers the opposite.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// OutPath is where the committed schema lives, relative to the repo root.
const OutPath = "pkg/contract/schema/envelope.schema.json"

func main() {
	b, err := Generate()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(OutPath, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "run this from the repository root:", err)
		os.Exit(1)
	}
}

type obj = map[string]any

// addedAfterFirstRelease are fields the current types always emit but that
// envelopes from earlier releases do not carry. They are not required by the
// schema, because the schema must accept every v1 envelope ever delivered;
// testdata/envelopes holds one per release and the validator test enforces it.
// A reader treats their absence as "not observed", never as zero.
var addedAfterFirstRelease = map[string]bool{
	"Envelope.baseline":              true,
	"Envelope.provisionalThresholds": true,
	"Summary.errored":                true,
	"Summary.skipped":                true,
}

var timeType = reflect.TypeOf(time.Time{})

// Generate returns the schema document, with a trailing newline.
func Generate() ([]byte, error) {
	defs := obj{}
	root := typeSchema(reflect.TypeOf(contract.Envelope{}), defs)
	doc := obj{
		"$schema":     "https://json-schema.org/draft/2020-12/schema",
		"$id":         contract.Version + "/envelope",
		"title":       "Envelope",
		"description": "The document delivered to a BurnInSink. Additive within a version: readers must ignore unknown properties.",
		"$defs":       defs,
	}
	for k, v := range root {
		doc[k] = v
	}
	// Properties that are closed vocabularies in the contract package.
	props := doc["properties"].(obj)
	props["version"] = obj{"const": contract.Version}
	// Any major, so the schema still parses a newer envelope far enough for a
	// reader to see its major and refuse it (contract.CheckReadable).
	props["schemaVersion"] = obj{
		"type":        "string",
		"pattern":     "^v[1-9][0-9]*$",
		"description": "Envelope schema major, \"" + contract.SchemaVersion + "\" for this schema. Absent means v1. Refuse a major you do not understand.",
	}
	reasons := make([]string, 0, len(contract.Reasons))
	for _, r := range contract.Reasons {
		reasons = append(reasons, string(r))
	}
	props["reason"] = obj{"enum": reasons}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// typeSchema returns the schema for t, hoisting named structs into defs and
// referring to them by $ref.
func typeSchema(t reflect.Type, defs obj) obj {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == timeType:
		return obj{"type": "string", "format": "date-time"}
	case t.Kind() == reflect.String:
		return obj{"type": "string"}
	case t.Kind() == reflect.Bool:
		return obj{"type": "boolean"}
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		return obj{"type": "integer"}
	case t.Kind() == reflect.Slice:
		return obj{"type": "array", "items": typeSchema(t.Elem(), defs)}
	case t.Kind() == reflect.Map:
		return obj{"type": "object", "additionalProperties": typeSchema(t.Elem(), defs)}
	case t.Kind() == reflect.Struct:
		return structSchema(t, defs)
	}
	panic("envelopeschema: unsupported type " + t.String())
}

func structSchema(t reflect.Type, defs obj) obj {
	props := obj{}
	required := []string{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		var s obj
		if ft.Kind() == reflect.Struct && ft != timeType {
			if _, ok := defs[ft.Name()]; !ok {
				defs[ft.Name()] = obj{} // break recursion before descending
				defs[ft.Name()] = structSchema(ft, defs)
			}
			s = obj{"$ref": "#/$defs/" + ft.Name()}
		} else {
			s = typeSchema(f.Type, defs)
		}
		props[name] = s
		if !strings.Contains(opts, "omitempty") && f.Type.Kind() != reflect.Pointer &&
			!addedAfterFirstRelease[t.Name()+"."+name] {
			required = append(required, name)
		}
	}
	out := obj{"type": "object", "properties": props}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}
