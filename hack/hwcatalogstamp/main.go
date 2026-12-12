// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command hwcatalogstamp writes the runner-side projection of pkg/hwcatalog
// into every runner that carries it, as zz_hwcatalog.go.
//
// Run it from the repository root after changing the catalog:
//
//	go run ./hack/hwcatalogstamp
//
// Each carrying runner has a test that fails when its copy differs from what
// this would write. See internal/hwcatalogstamp for why it is a copy.
package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/baldwinSPC/glimmer-burnin/internal/hwcatalogstamp"
)

func main() {
	src, err := hwcatalogstamp.Render()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, r := range hwcatalogstamp.Runners {
		dir := filepath.Join("runners", r)
		if _, err := os.Stat(dir); err != nil {
			fmt.Fprintln(os.Stderr, "run this from the repository root:", err)
			os.Exit(1)
		}
		dst := filepath.Join(dir, hwcatalogstamp.FileName)
		if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, src) {
			continue
		}
		if err := os.WriteFile(dst, src, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("stamped", dst)
	}
}
