// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package kernsigstamp

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Every managed copy must equal what the generator would write now. Regenerate
// with: go run ./hack/kernsigstamp
func TestCopiesMatchTheTable(t *testing.T) {
	root := filepath.Join("..", "..")
	goSrc, err := RenderGo()
	if err != nil {
		t.Fatal(err)
	}
	check := func(path string, want []byte) {
		got, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			t.Errorf("%s: %v (run go run ./hack/kernsigstamp)", path, err)
			return
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s has drifted from pkg/kernsig; run go run ./hack/kernsigstamp", path)
		}
	}
	for _, d := range GoDirs {
		check(filepath.Join("runners", d, GoName), goSrc)
	}
	for _, d := range HeaderDirs {
		check(filepath.Join("runners", d, HeaderName), RenderHeader())
	}
	for _, d := range MachineCheckHeaderDirs {
		check(filepath.Join("runners", d, MachineCheckHeaderName), RenderMachineCheckHeader())
	}
}
