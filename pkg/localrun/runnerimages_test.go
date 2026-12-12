package localrun

import (
	"reflect"
	"testing"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The image handed to the runtime is recorded once per distinct image, for
// every attempt the runtime actually ran — an errored container still ran.
func TestRunnerImagesNameTheImageThatRan(t *testing.T) {
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 2),
		&fakeRuntime{steps: []Execution{exits(3, "broke\n"), exits(0, "tflops=1\n")}})
	if got.Phase != api.RunPassed {
		t.Fatalf("phase = %s: %s", got.Phase, got.Message)
	}
	if want := []string{"example.invalid/runner:test"}; !reflect.DeepEqual(got.RunnerImages, want) {
		t.Errorf("RunnerImages = %v, want %v", got.RunnerImages, want)
	}
}

// A runtime that could not run the container ran no image, and the result
// must not claim one did.
func TestRunnerImagesAreAbsentWhenNothingRan(t *testing.T) {
	got := runOne(t, onePlan(PlannedTest{Name: "t", Spec: testSpec(), Required: true}, 0), &fakeRuntime{})
	if got.Phase != api.RunError {
		t.Fatalf("phase = %s, want Error", got.Phase)
	}
	if len(got.RunnerImages) != 0 {
		t.Errorf("RunnerImages = %v, want none: the runtime never ran the container", got.RunnerImages)
	}
}

func TestAddSorted(t *testing.T) {
	var l []string
	for _, v := range []string{"b", "", "a", "b", "c", "a"} {
		l = addSorted(l, v)
	}
	if want := []string{"a", "b", "c"}; !reflect.DeepEqual(l, want) {
		t.Errorf("got %v, want %v", l, want)
	}
}
