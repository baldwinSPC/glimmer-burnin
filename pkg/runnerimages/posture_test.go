package runnerimages

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// builtinKinds is every kind this project ships a runner for.
func builtinKinds() []contract.TestKind {
	var out []contract.TestKind
	for k := range All() {
		out = append(out, k)
	}
	for _, k := range WithoutDefault() {
		if k != contract.KindCustom {
			out = append(out, k)
		}
	}
	return out
}

// Every built-in kind has a row, and the table names no kind that is not one. A
// new kind that forgot its row would silently run with the custom-runner
// posture — a hardening loss nobody decided on.
func TestEveryBuiltinKindHasAPosture(t *testing.T) {
	known := map[contract.TestKind]bool{}
	for _, k := range builtinKinds() {
		known[k] = true
		row, ok := postures[k]
		if !ok {
			t.Errorf("kind %q has no row in the posture table", k)
			continue
		}
		if !row.ReadOnlyRoot && row.Why == "" {
			t.Errorf("kind %q keeps a writable root without saying why", k)
		}
	}
	for k := range postures {
		if !known[k] {
			t.Errorf("the posture table has a row for %q, which is not a built-in kind", k)
		}
	}
	if _, ok := postures[contract.KindCustom]; ok {
		t.Error("KindCustom must not have a row: its image is the author's")
	}
}

// NonRoot is a claim about the IMAGES, and the images are in this repository:
// every runner Dockerfile for a NonRoot kind (and its -rocm sibling, which the
// samples point imagesByVendor at) must end on the non-root uid. Otherwise a
// dispatcher insisting on non-root would refuse the project's own runner.
func TestNonRootKindsShipNonRootImages(t *testing.T) {
	root := filepath.Join("..", "..", "runners")
	for kind, row := range postures {
		if !row.NonRoot {
			continue
		}
		for _, dir := range []string{string(kind), string(kind) + "-rocm"} {
			data, err := os.ReadFile(filepath.Join(root, dir, "Dockerfile"))
			if err != nil {
				if dir == string(kind) {
					t.Errorf("kind %q is NonRoot but runners/%s/Dockerfile cannot be read: %v", kind, dir, err)
				}
				continue
			}
			last := ""
			for _, line := range strings.Split(string(data), "\n") {
				if f := strings.Fields(line); len(f) == 2 && f[0] == "USER" {
					last = f[1]
				}
			}
			if last != "65532:65532" {
				t.Errorf("runners/%s/Dockerfile ends on USER %q; kind %q is marked NonRoot (uid:gid %d:%d)",
					dir, last, kind, NonRootUID, NonRootUID)
			}
		}
	}
}
