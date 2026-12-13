package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The committed schema must be what the Go types generate. Without this the
// published document drifts from the code it claims to describe, silently.
func TestSchemaIsCurrent(t *testing.T) {
	want, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join("..", "..", OutPath))
	if err != nil {
		t.Fatalf("%v — run `go run ./hack/envelopeschema` from the repo root", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale — run `go run ./hack/envelopeschema` from the repo root and commit the result", OutPath)
	}
}

// Required properties are exactly those the Go type always emits, and the
// schema must stay open to additions.
func TestSchemaShape(t *testing.T) {
	b, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"deliveryId"`, `"RunPhaseChanged"`, `"burnin.glimmer.ai/v1alpha1"`, `"date-time"`} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("schema lacks %s", want)
		}
	}
	if bytes.Contains(b, []byte(`"additionalProperties": false`)) {
		t.Error("schema must not forbid additional properties: the envelope is additive within a version\n" + s)
	}
}

// Importers are told to validate against the committed schema rather than
// import Go packages. The doc that says so must name the path the schema is
// actually written to, or that advice points at nothing.
func TestImporterDocNamesTheSchemaPath(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "importing-run-summaries.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(doc, []byte(OutPath)) {
		t.Errorf("docs/importing-run-summaries.md does not name %s", OutPath)
	}
	if _, err := os.Stat(filepath.Join("..", "..", OutPath)); err != nil {
		t.Errorf("%s: %v", OutPath, err)
	}
}
