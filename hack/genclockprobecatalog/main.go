// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command genclockprobecatalog is `go run ./hack/genclockprobecatalog`: it
// rewrites the hwcatalog_gen.h copies in runners/clockprobe and runners/clockprobe-rocm from pkg/hwcatalog. Run it from
// the repository root after changing a catalog value that clockprobe compares.
package main

import (
	"fmt"
	"os"

	"github.com/baldwinSPC/glimmer-burnin/internal/hwcatalogc"
)

func main() {
	for _, h := range hwcatalogc.Headers {
		if err := os.WriteFile(h, []byte(hwcatalogc.Render()), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "genclockprobecatalog:", err)
			os.Exit(1)
		}
	}
}
