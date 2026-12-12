// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package hwcatalogc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHeaderMatchesCatalog is the drift guard: the runner compares against the
// checked-in header, so it must be exactly what the catalog renders.
func TestHeaderMatchesCatalog(t *testing.T) {
	for _, h := range Headers {
		got, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(h)))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != Render() {
			t.Errorf("%s is stale; run: go run ./hack/genclockprobecatalog", h)
		}
	}
}

func TestRenderCarriesKnownValuesOnly(t *testing.T) {
	out := Render()
	if !strings.Contains(out, `{0x10de, 0x2331, "NVIDIA H100 PCIe", 350, 0, 0},`) {
		t.Errorf("H100 PCIe's catalogued default power is missing:\n%s", out)
	}
	// Max power is a configurable ceiling, not an expected enforced limit.
	if strings.Contains(out, "700") {
		t.Errorf("a max-power figure leaked into the table:\n%s", out)
	}
	if !strings.Contains(out, `{0, 0, "", 0, 0, 0},`) {
		t.Error("table has no terminator row")
	}
}
