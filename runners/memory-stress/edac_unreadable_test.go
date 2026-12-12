// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This file is byte-identical in every runner that shares edac.go.

// unreadableDIMMTree is a sysfs root with one readable controller and the
// given dimm<M> slots, each slot's value written to both of its counters.
func unreadableDIMMTree(t *testing.T, slots map[string]string) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, v string) {
		p := filepath.Join(root, edacMCDir, "mc0", rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ce_count", "0")
	write("ue_count", "0")
	for slot, v := range slots {
		write(slot+"/dimm_ce_count", v)
		write(slot+"/dimm_ue_count", v)
	}
	return root
}

// n/a is a positive claim that the driver has no per-DIMM answer. A DIMM the
// driver publishes but whose counters could not be read is the opposite: the
// answer exists and was not read. Its per-DIMM metrics are then OMITTED, so a
// RequiredIfMeasurable gate on dimmUncorrectedDelta fails closed instead of
// being skipped, and the worst of the DIMMs that were read is not passed off
// as the worst DIMM.
func TestEDACUnreadableDIMMIsOmittedNotNA(t *testing.T) {
	for _, tc := range []struct {
		name       string
		slots      map[string]string
		want       string // dimm_uncorrected_delta; "" means omitted
		unreadable string // a slot the log must name
	}{
		{"every DIMM unreadable", map[string]string{"dimm0": "garbage", "dimm1": "garbage"}, "", "mc0/dimm0"},
		{"one of several unreadable", map[string]string{"dimm0": "0", "dimm1": "garbage", "dimm2": "0"}, "", "mc0/dimm1"},
		{"no dimm directories", nil, "n/a", ""},
		{"every DIMM readable", map[string]string{"dimm0": "0", "dimm1": "0"}, "0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := unreadableDIMMTree(t, tc.slots)
			before := probeEDAC(root)
			if tc.unreadable != "" {
				if _, ok := before.unreadable[tc.unreadable]; !ok {
					t.Errorf("probe did not record %s as unreadable: %v", tc.unreadable, before.unreadable)
				}
				if _, ok := before.detail[tc.unreadable]; ok {
					t.Errorf("probe recorded unreadable %s as a reading", tc.unreadable)
				}
			}
			m := map[string]string{}
			rep := emitEDAC(func(k, v string) { m[k] = v }, before, probeEDAC(root))

			if m["edac_status"] != "ok" || m["edac_ue_delta"] != "0" || !rep.measured {
				t.Errorf("the controller totals must stand whatever the slots do: %v", m)
			}
			got, has := m["dimm_uncorrected_delta"]
			switch {
			case tc.want == "" && has:
				t.Errorf("dimm_uncorrected_delta = %q, want it omitted: a DIMM went unread", got)
			case tc.want != "" && got != tc.want:
				t.Errorf("dimm_uncorrected_delta = %q (present=%v), want %q", got, has, tc.want)
			}
			if tc.want == "" {
				for _, k := range []string{"dimm_corrected_per_hour", "edac_dimms"} {
					if v, ok := m[k]; ok {
						t.Errorf("%s = %q, want it omitted", k, v)
					}
				}
				if !strings.Contains(strings.Join(rep.notes, "\n"), tc.unreadable) {
					t.Errorf("no note names the unread slot %s: %q", tc.unreadable, rep.notes)
				}
			}
			if tc.want == "n/a" && m["dimm_corrected_per_hour"] != "n/a" {
				t.Errorf("dimm_corrected_per_hour = %q, want n/a", m["dimm_corrected_per_hour"])
			}
		})
	}
}
