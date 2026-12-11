// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// Kernel command line (#728): the boot parameters that change what a benchmark
// means. The issue names /proc/cmdline and no parameters, so these four are a
// choice: each is a setting a performance fleet pins and a node can drift on.
// A boolean is 1 when the parameter is present, 0 when it is absent, and n/a
// only when the command line could not be read.
//
// The full line is Evidence (it may carry site-specific values), with a digest
// so two nodes' lines compare without reading either.
func cmdlineMetrics(procfs string) []kv {
	bools := []string{"cmdlineMitigationsOff", "cmdlineIsolcpus", "cmdlineHugepagesSet", "cmdlineIommuOn"}
	b, err := os.ReadFile(filepath.Join(procfs, "cmdline"))
	line := strings.Join(strings.Fields(string(b)), " ")
	if err != nil || line == "" {
		out := make([]kv, len(bools))
		for i, k := range bools {
			out[i] = kv{k, notAvailable}
		}
		return out
	}
	has := map[string]string{}
	for _, f := range strings.Fields(line) {
		k, v, _ := strings.Cut(f, "=")
		has[k] = v
	}
	flag := func(ok bool) string {
		if ok {
			return "1"
		}
		return "0"
	}
	_, iso := has["isolcpus"]
	_, hp := has["hugepages"]
	_, hpz := has["hugepagesz"]
	iommu := has["intel_iommu"] == "on" || has["amd_iommu"] == "on" || has["iommu"] == "pt" || has["iommu.passthrough"] == "1"
	sum := sha256.Sum256([]byte(line))
	return []kv{
		{"cmdline", line},
		{"cmdlineDigest", hex.EncodeToString(sum[:])[:16]},
		{"cmdlineMitigationsOff", flag(has["mitigations"] == "off")},
		{"cmdlineIsolcpus", flag(iso)},
		{"cmdlineHugepagesSet", flag(hp || hpz)},
		{"cmdlineIommuOn", flag(iommu)},
	}
}
