package ocpreport

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
)

// The schema under testdata/ocp-diag-core is the official ocp-diag-core
// json_spec/output set, vendored unmodified under its MIT licence (LICENSE in
// that directory). Every line the renderer emits must validate against root.json.
func TestOutputValidatesAgainstTheOfficialSchema(t *testing.T) {
	c := jsonschema.NewCompiler()
	files, _ := filepath.Glob("testdata/ocp-diag-core/output/*.json")
	if len(files) == 0 {
		t.Fatal("vendored schema is missing")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		id := doc.(map[string]any)["$id"].(string)
		if err := c.AddResource(id, doc); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := c.Compile("https://github.com/opencomputeproject/ocp-diag-core/output")
	if err != nil {
		t.Fatalf("compiling schema: %v", err)
	}

	cases := map[string]report.Input{
		"failed":    input("Failed", false, pass, fail, errored),
		"passed":    input("Passed", false, pass),
		"baseline":  input("Passed", true, pass),
		"running":   input("Running", false, pass),
		"unknown":   input("Passed", false, contract.TestResult{Name: "x", Phase: "Quarantined"}),
		"skipped":   input("Passed", false, contract.TestResult{Name: "s", Phase: "Skipped", Nodes: []string{"n1"}}),
		"no result": input("Passed", false),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			for i, l := range bytes.Split(bytes.TrimSpace(render(t, in)), []byte("\n")) {
				v, err := jsonschema.UnmarshalJSON(bytes.NewReader(l))
				if err != nil {
					t.Fatal(err)
				}
				if err := schema.Validate(v); err != nil {
					t.Errorf("line %d does not validate: %v\n%s", i, err, l)
				}
			}
		})
	}
}
