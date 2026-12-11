package localrun

import (
	"strings"
	"testing"
)

const fenced = "-----BEGIN BURNIN ARTIFACT telemetry.jsonl application/x-ndjson-----\n" +
	"{\"device\": 0, \"t\": 1.00, \"warmup\": false, \"smMHz\": 2400}\n" +
	"-----END BURNIN ARTIFACT-----\n"

// The artifacts a result carries are the settling attempt's, the same attempt
// its Metrics came from, so a retry that passes cannot keep its errored
// predecessor's evidence.
func TestAResultCarriesTheSettlingAttemptsArtifacts(t *testing.T) {
	got := runOne(t, onePlan(PlannedTest{Name: "soak", Spec: testSpec(), Required: true}, 1),
		&fakeRuntime{steps: []Execution{
			exits(3, "first=1\n"+strings.Replace(fenced, "2400", "1", 1)),
			exits(0, "second=2\n"+fenced),
		}})
	if len(got.Artifacts) != 1 {
		t.Fatalf("got %d artifacts, want 1", len(got.Artifacts))
	}
	a := got.Artifacts[0]
	if a.Name != "telemetry.jsonl" || !strings.Contains(a.Payload, "2400") || a.Digest == "" {
		t.Errorf("artifact %+v is not the passing attempt's", a)
	}
	if got.Metrics["second"] != "2" {
		t.Errorf("metrics %v", got.Metrics)
	}
}
