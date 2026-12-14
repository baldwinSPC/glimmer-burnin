// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// This file answers one question when xpu-smi gave no usable result: is the
// Level Zero user-mode stack that zeInit needs actually in this image?
//
// Nothing injects it. Intel's Kubernetes GPU device plugin hands a pod /dev/dri
// device nodes and no libraries (cmd/gpu_plugin/README.md in
// intel/intel-device-plugins-for-kubernetes: "User Space Drivers (UMDs) within
// containers [must] match KMDs used on the nodes they run"), unlike the NVIDIA
// container toolkit's libcuda.so.1. The Level Zero loader finds the GPU driver
// by name -- libze_intel_gpu.so.1 -- in LD_LIBRARY_PATH and then a fixed list of
// system library directories (source/loader/linux/driver_discovery_lin.cpp in
// oneapi-src/level-zero), so an image without that file has no driver and
// zeInit fails. That is the failure this file names, rather than leaving it as
// "xpu-smi diag: exit status 1".
//
// The check runs ONLY after xpu-smi failed to produce components. A run whose
// components parsed is judged by decide() alone; this file never turns a
// measured Pass or Fail into anything else. It only makes an Error say why.
package main

import (
	"os"
	"path/filepath"
	"strings"
)

// umdComponent is one library zeInit cannot succeed without.
type umdComponent struct {
	file string // soname looked up on the search path
	what string // what it is and where this image gets it
}

// umdComponents is the set the Dockerfile's umd stage installs and checks with
// ldd: the loader, the GPU driver the loader dlopens, and the two libraries
// that driver is linked against (compiler and memory manager).
var umdComponents = []umdComponent{
	{"libze_loader.so.1", "Level Zero loader (oneapi-src/level-zero, package libze1)"},
	{"libze_intel_gpu.so.1", "Level Zero GPU driver (Intel compute-runtime, package libze-intel-gpu1)"},
	{"libigc.so.2", "Intel Graphics Compiler (package intel-igc-core-2)"},
	{"libigdgmm.so.12", "Intel GMM library (package libigdgmm12)"},
}

// defaultUMDDirs are the directories the Level Zero loader searches after
// LD_LIBRARY_PATH, narrowed to the ones an amd64 Debian-family image uses.
var defaultUMDDirs = []string{
	"/usr/lib/x86_64-linux-gnu", "/lib/x86_64-linux-gnu",
	"/usr/lib", "/lib", "/usr/lib64", "/lib64", "/usr/local/lib",
}

// umdSearchDirs is where to look: LD_LIBRARY_PATH first, as the loader does,
// then BURNIN_XPU_UMD_DIRS (a colon-separated list that REPLACES the default
// system directories; it exists so a host test can point the check at a
// scratch directory) or else the defaults.
func umdSearchDirs(getenv func(string) string) []string {
	var dirs []string
	for _, d := range strings.Split(getenv("LD_LIBRARY_PATH"), ":") {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	if override := getenv("BURNIN_XPU_UMD_DIRS"); override != "" {
		for _, d := range strings.Split(override, ":") {
			if d != "" {
				dirs = append(dirs, d)
			}
		}
		return dirs
	}
	return append(dirs, defaultUMDDirs...)
}

// missingUMD returns the descriptions of the required libraries found in none
// of dirs. A directory that cannot be read counts as not containing the file.
func missingUMD(dirs []string) []string {
	var missing []string
	for _, c := range umdComponents {
		found := false
		for _, d := range dirs {
			// Stat follows symlinks, so a dangling soname link is "missing".
			if _, err := os.Stat(filepath.Join(d, c.file)); err == nil {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, c.file+" ("+c.what+")")
		}
	}
	return missing
}

// zeInitFailureTokens are Level Zero's own names for "the driver could not be
// initialised": the entry point and the result codes zeInit returns for it
// (ze_result_t in the Level Zero specification). Matching them is best effort:
// what xpu-smi prints when zeInit fails has not been captured (#474), so a
// miss only means the original reason is reported unchanged.
var zeInitFailureTokens = []string{
	"zeInit",
	"ZE_RESULT_ERROR_UNINITIALIZED",
	"ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE",
	"ZE_RESULT_ERROR_UNSUPPORTED_VERSION",
}

// zeInitText returns the first line of any of texts that names a zeInit
// failure, or "".
func zeInitText(texts ...string) string {
	for _, t := range texts {
		for _, line := range strings.Split(t, "\n") {
			for _, tok := range zeInitFailureTokens {
				if strings.Contains(line, tok) {
					return strings.TrimSpace(line)
				}
			}
		}
	}
	return ""
}

// explainNoResult is the Error reason for a run where xpu-smi produced no
// components. base is what the runner would otherwise have said, texts are
// xpu-smi's stdout and stderr. Order matters: a missing library is the most
// actionable cause and is checked first; then an explicit zeInit failure from
// xpu-smi with the stack present (the driver does not match the node's kernel
// driver, or no device node was granted); otherwise base, unchanged.
func explainNoResult(base string, dirs []string, texts ...string) string {
	if missing := missingUMD(dirs); len(missing) > 0 {
		return "zeInit cannot succeed: Level Zero user-mode driver component missing from the image: " +
			strings.Join(missing, "; ") + " (searched " + strings.Join(dirs, ":") + "); " + base
	}
	if line := zeInitText(texts...); line != "" {
		return "zeInit failed with the user-mode driver present (its version may not match the node's kernel driver, " +
			"or no /dev/dri render node was granted): " + line
	}
	return base
}
