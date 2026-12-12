// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command fabriccountersstamp writes internal/fabriccounters into every Go
// fabric runner as zz_fabriccounters*.go.
//
// Run it from the repository root after changing the reader:
//
//	go run ./hack/fabriccountersstamp
//
// internal/fabriccountersstamp's test fails when a copy differs from what this
// would write. See that package for why it is a copy.
package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/baldwinSPC/glimmer-burnin/internal/fabriccountersstamp"
)

func main() {
	files, err := fabriccountersstamp.Render(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "run this from the repository root:", err)
		os.Exit(1)
	}
	for _, r := range fabriccountersstamp.Runners {
		dir := filepath.Join("runners", r)
		if _, err := os.Stat(dir); err != nil {
			fmt.Fprintln(os.Stderr, "run this from the repository root:", err)
			os.Exit(1)
		}
		for name, src := range files {
			dst := filepath.Join(dir, name)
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
}
