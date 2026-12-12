package runner

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func TestSilent(t *testing.T) {
	rows := []struct {
		name   string
		stdout string
		silent bool
	}{
		{"nothing at all", "", true},
		{"a non-marker line", "done\n", true},
		{"a stack trace", "panic: boom\n/src/main.go:132 +0x1d\n", true},
		{"a pass marker", "FP4_GEMM_PASS\n", false},
		{"a pass marker with prose", "CPU_BENCH_PASS: measured\n", false},
		{"a metric", "tflops=101\n", false},
		{"an n/a declaration", "eccErrors=n/a\n", false},
		{"a lower-case pass word is not a marker", "all tests pass\n", true},
		{"a marker not at line start is not a marker", "note: FP4_GEMM_PASS\n", true},
	}
	for _, r := range rows {
		got := Parse("compute-smoke", r.stdout, 0)
		if got.Silent() != r.silent {
			t.Errorf("%s: Silent() = %v, want %v", r.name, got.Silent(), r.silent)
		}
	}
}

func TestOutputRequired(t *testing.T) {
	for _, k := range contract.BuiltInKinds {
		if !OutputRequired(k, false) {
			t.Errorf("built-in kind %s must owe output", k)
		}
	}
	if OutputRequired(contract.KindCustom, false) {
		t.Error("custom must keep exit-0-is-the-gate unless requireOutput is set")
	}
	if OutputRequired("somebody-elses-kind", false) {
		t.Error("an unrecognised kind is somebody else's runner and must behave like custom")
	}
	if !OutputRequired(contract.KindCustom, true) {
		t.Error("requireOutput must hold custom to the rule")
	}
}
