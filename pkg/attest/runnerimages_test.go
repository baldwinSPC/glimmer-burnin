package attest

import (
	"reflect"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func TestVerdictOfNamesEveryRunnerImageOnce(t *testing.T) {
	v := VerdictOf(&contract.Envelope{Results: []contract.TestResult{
		{Name: "a", RunnerImages: []string{"r/b@sha256:2", "r/a@sha256:1"}},
		{Name: "b", RunnerImages: []string{"r/a@sha256:1", ""}},
		{Name: "resolve"}, // synthetic: ran nothing
	}})
	if want := []string{"r/a@sha256:1", "r/b@sha256:2"}; !reflect.DeepEqual(v.RunnerImages, want) {
		t.Errorf("RunnerImages = %v, want %v", v.RunnerImages, want)
	}
	if v := VerdictOf(&contract.Envelope{Results: []contract.TestResult{{Name: "resolve"}}}); v.RunnerImages != nil {
		t.Errorf("no image ran, but the verdict names %v", v.RunnerImages)
	}
}
