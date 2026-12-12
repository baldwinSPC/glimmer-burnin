// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command kernsigstamp writes pkg/kernsig into every runner that carries it:
// zz_kernsig.go (table and matcher) into each Go runner that watches the kernel
// log, kernsig_table.h beside each kmsg_watch.h, and machine_check_table.h where
// a runner counts host machine checks.
//
// Run it from the repository root after changing the table:
//
//	go run ./hack/kernsigstamp
//
// internal/kernsigstamp has a test that fails when a copy differs.
package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/baldwinSPC/glimmer-burnin/internal/kernsigstamp"
)

func main() {
	goSrc, err := kernsigstamp.RenderGo()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, d := range kernsigstamp.GoDirs {
		write(filepath.Join("runners", d, kernsigstamp.GoName), goSrc)
	}
	for _, d := range kernsigstamp.HeaderDirs {
		write(filepath.Join("runners", d, kernsigstamp.HeaderName), kernsigstamp.RenderHeader())
	}
	for _, d := range kernsigstamp.MachineCheckHeaderDirs {
		write(filepath.Join("runners", d, kernsigstamp.MachineCheckHeaderName), kernsigstamp.RenderMachineCheckHeader())
	}
}

func write(dst string, src []byte) {
	if _, err := os.Stat(filepath.Dir(dst)); err != nil {
		fmt.Fprintln(os.Stderr, "run this from the repository root:", err)
		os.Exit(1)
	}
	if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, src) {
		return
	}
	if err := os.WriteFile(dst, src, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("stamped", dst)
}
