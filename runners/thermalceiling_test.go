// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The -rocm thermal ceilings are per device class (thermal-soak-rocm/
// thermal_ceiling.h). Two things must stay true as images grow targets, and
// neither is visible to the C++ unit test, which only sees the table:
//
//   - every CDNA arch an image is BUILT for has a ceiling row, so a new
//     GPU_TARGETS entry cannot quietly be judged against the Halo fallback;
//   - every -rocm runner that judges a temperature reads the table rather than
//     carrying a ceiling of its own.

var gfxTarget = regexp.MustCompile(`gfx[0-9a-f]+`)

// rocmRunners are the runner directories for AMD images.
func rocmRunners(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, d := range runnerDirs(t) {
		if strings.HasSuffix(d, "-rocm") {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		t.Fatal("found no *-rocm runner directories, which cannot be right")
	}
	return out
}

// tableArchs returns the arch of every row in thermal_ceiling.h's kClasses.
func tableArchs(t *testing.T) map[string]bool {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("thermal-soak-rocm", "thermal_ceiling.h"))
	if err != nil {
		t.Fatal(err)
	}
	rows := regexp.MustCompile(`(?m)^\s*\{"(gfx[0-9a-f]+)",`).FindAllStringSubmatch(string(body), -1)
	out := map[string]bool{}
	for _, r := range rows {
		out[r[1]] = true
	}
	return out
}

func isCDNA(arch string) bool { return strings.HasPrefix(arch, "gfx9") }

func TestEveryBuiltCDNAArchHasThermalCeilings(t *testing.T) {
	table := tableArchs(t)

	// The catalogued CDNA set is at least these, whether or not an image builds
	// them yet: the campaign runs gfx942 and gfx950 and the table is the
	// contract for them.
	for _, a := range []string{"gfx90a", "gfx942", "gfx950", "gfx1151"} {
		if !table[a] {
			t.Errorf("thermal_ceiling.h has no row for %s", a)
		}
	}

	targets := regexp.MustCompile(`(?m)^ARG GPU_TARGETS="([^"]*)"`)
	for _, d := range rocmRunners(t) {
		body, err := os.ReadFile(filepath.Join(d, "Dockerfile"))
		if err != nil {
			continue
		}
		for _, m := range targets.FindAllStringSubmatch(string(body), -1) {
			list := m[1]
			if strings.TrimSpace(list) == "" {
				// Empty is the shared rocm_targets list, which is what the
				// image then builds.
				shared, err := os.ReadFile(filepath.Join(d, "rocm_targets"))
				if err != nil {
					t.Errorf("%s: GPU_TARGETS is empty and there is no rocm_targets to build from: %v", d, err)
					continue
				}
				list = ""
				for _, l := range strings.Split(string(shared), "\n") {
					if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
						list += l + " "
					}
				}
			}
			for _, a := range gfxTarget.FindAllString(list, -1) {
				if isCDNA(a) && !table[a] {
					t.Errorf("%s builds for %s, a CDNA arch with no row in thermal-soak-rocm/thermal_ceiling.h",
						d, a)
				}
			}
		}
	}
}

func TestEveryRocmRunnerThatJudgesTemperatureReadsTheClassCeilings(t *testing.T) {
	// A runner judges temperature when it compares a peak against a limit.
	judges := regexp.MustCompile(`(?i)peakTempC\s*>|exceeded the .*ceiling|thermalceil::judge`)
	found := 0
	for _, d := range rocmRunners(t) {
		srcs, _ := filepath.Glob(filepath.Join(d, "*.cc"))
		for _, src := range srcs {
			if strings.HasSuffix(src, "_test.cc") {
				continue
			}
			body, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if !judges.Match(body) {
				continue
			}
			found++
			s := string(body)
			if !strings.Contains(s, `#include "thermal_ceiling.h"`) || !strings.Contains(s, "thermalceil::forDevices") {
				t.Errorf("%s judges a temperature without reading thermal_ceiling.h's class ceilings", src)
			}
			docker, err := os.ReadFile(filepath.Join(d, "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			if !regexp.MustCompile(`(?m)^COPY\s.*\bthermal_ceiling\.h\b`).Match(docker) {
				t.Errorf("%s/Dockerfile does not COPY thermal_ceiling.h, so the image would not build", d)
			}
			if _, err := os.Stat(filepath.Join(d, "thermal_ceiling.h")); err != nil {
				t.Errorf("%s includes thermal_ceiling.h but does not carry it: %v", d, err)
			}
		}
	}
	// Asserted, not assumed: a rename that stops the pattern matching would
	// otherwise leave this passing while checking nothing.
	if found == 0 {
		t.Fatal("no -rocm runner was found judging a temperature; thermal-soak-rocm must, " +
			"so the detection pattern has stopped matching")
	}
}

// The shared soak engine reads temperatures through hwmon_labels.h, so every
// runner carrying the engine must carry and COPY the header too, or its image
// fails to build. sharedsource_test.go holds the copies identical.
func TestSoakEngineRunnersShipHwmonLabels(t *testing.T) {
	n := 0
	for _, d := range rocmRunners(t) {
		if _, err := os.Stat(filepath.Join(d, "soak_core_rocm.h")); err != nil {
			continue
		}
		n++
		if _, err := os.Stat(filepath.Join(d, "hwmon_labels.h")); err != nil {
			t.Errorf("%s carries soak_core_rocm.h but not hwmon_labels.h", d)
		}
		docker, err := os.ReadFile(filepath.Join(d, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`(?m)^COPY\s.*\bhwmon_labels\.h\b`).Match(docker) {
			t.Errorf("%s/Dockerfile does not COPY hwmon_labels.h", d)
		}
	}
	if n < 2 {
		t.Fatalf("expected the two soak runners, found %d; the detection has stopped matching", n)
	}
}
