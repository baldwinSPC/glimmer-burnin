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

// Every runner that carries kmsg_watch.h must be stamped: the watch includes
// kernsig_table.h, and a copy the generator does not list is never regenerated,
// so it keeps whatever table it was copied with while the rest move on.
func TestEveryKmsgWatchIsStamped(t *testing.T) {
	watches, err := filepath.Glob(filepath.Join("..", "..", "runners", "*", "kmsg", "kmsg_watch.h"))
	if err != nil {
		t.Fatal(err)
	}
	if len(watches) == 0 {
		t.Fatal("found no runners/*/kmsg/kmsg_watch.h, which cannot be right")
	}
	stamped := map[string]bool{}
	for _, d := range HeaderDirs {
		stamped[d] = true
	}
	for _, w := range watches {
		dir := filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(filepath.Dir(w))), "kmsg"))
		if !stamped[dir] {
			t.Errorf("runners/%s carries kmsg_watch.h but is not in HeaderDirs, so its kernsig_table.h is never regenerated", dir)
		}
	}
}
