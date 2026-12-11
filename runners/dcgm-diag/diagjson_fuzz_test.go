package main

import (
	"os"
	"testing"
)

// FuzzParseDiagJSON feeds arbitrary stdout to the dcgmi document reader. The
// document comes from a vendor tool on the node being judged, so the only
// acceptable outcomes are a result or an error: never a panic, and the counts
// must stay internally consistent.
//
// Run it with: go test ./runners/dcgm-diag -run '^$' -fuzz '^FuzzParseDiagJSON$' -fuzztime 60s
func FuzzParseDiagJSON(f *testing.F) {
	f.Add(`{}`)
	f.Add(`banner {"name":"x","version":"4","results":[]} trailer`)
	f.Add(`{"a":{"a":{"a":{"name":"t","status":"Fail","info":["x"]}}}}`)
	f.Add(`}{`)
	f.Add("")
	if ents, err := os.ReadDir("testdata"); err == nil {
		for _, e := range ents {
			if b, err := os.ReadFile("testdata/" + e.Name()); err == nil {
				f.Add(string(b))
			}
		}
	}

	f.Fuzz(func(t *testing.T, stdout string) {
		r, err := parseDiagJSON(stdout)
		if err != nil {
			return
		}
		c := r.Counts()
		if c.Executed != c.Passed+c.Failed+c.Warned+len(c.ExcusedNames) {
			t.Fatalf("Executed=%d but pass+fail+warn+excused=%d", c.Executed, c.Passed+c.Failed+c.Warned+len(c.ExcusedNames))
		}
		if c.Total != c.Passed+c.Failed+c.Warned+c.Skipped+c.NotRun {
			t.Fatalf("Total=%d does not partition into outcomes: %+v", c.Total, c)
		}
	})
}
