// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package runners

import (
	"fmt"
	"os"
)

// probeODirect: O_DIRECT is Linux's. Elsewhere the harness builds the runners
// with O_DIRECT defined as 0 (gdsShimExtra), so any writable directory serves;
// the probe checks only that dir is one.
func probeODirect(dir string) error {
	f, err := os.CreateTemp(dir, ".glimmer-odirect-probe-")
	if err != nil {
		return fmt.Errorf("creating a file: %w", err)
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}
