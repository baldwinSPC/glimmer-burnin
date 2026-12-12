// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/kernsig"
)

// FuzzKmsgMachineCheck holds the /dev/kmsg reader and the machine-check
// classifier to their contract over any record the kernel log can hold: no
// panic; the message is the record's text after the first ';' (or the whole
// record); a match is one of the table's severities, and a row's Requires
// substring is present whenever that row is the one that matched.
//
// Run it with: go test ./pkg/nodetelemetry -run '^$' -fuzz '^FuzzKmsgMachineCheck$' -fuzztime 60s
func FuzzKmsgMachineCheck(f *testing.F) {
	f.Add("3,1234,5678,-;mce: [Hardware Error]: CPU 0: Machine Check Exception: 5 Bank 4: b200000000070005")
	f.Add("3,1,2,-;mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 7: 9c00000000010090")
	f.Add("4,1,2,-;mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 7: bc00000000010090")
	f.Add("4,9,9,-;mce: [Hardware Error]: Machine check events logged")
	f.Add("3,1,2,-;{1}[Hardware Error]: event severity: fatal")
	f.Add("3,1,2,-;{1}[Hardware Error]: event severity: corrected")
	f.Add("0,1,2,-;EDAC MC0: 1 UE memory read error on CPU_SrcID#0")
	f.Add("4,1,2,-;EDAC MC1: 12 CE memory read error")
	f.Add("3,1,2,-;Memory failure: 0x1234: recovery action for dirty LRU page: Recovered")
	f.Add("no semicolon at all Machine Check: 0 Bank 1: 0000000000000000")
	f.Add(";;;")
	f.Add("")

	f.Fuzz(func(t *testing.T, rec string) {
		msg := kmsgMessage(rec)
		if !strings.HasSuffix(rec, msg) {
			t.Fatalf("message %q is not the tail of record %q", msg, rec)
		}
		if i := strings.IndexByte(rec, ';'); i >= 0 && msg != rec[i+1:] {
			t.Fatalf("message %q is not the text after the first ';' of %q", msg, rec)
		}
		sev, ok := classifyMachineCheck(msg)
		if !ok {
			return
		}
		if sev != kernsig.Warn && sev != kernsig.Fatal {
			t.Fatalf("machine check classified with severity %d, which no row carries", sev)
		}
		for _, r := range kernsig.MachineChecks {
			if r.Requires != "" && !strings.Contains(msg, r.Requires) {
				continue
			}
			if mceRes[indexOfRow(r.Class)].MatchString(msg) {
				if r.Severity != sev {
					t.Fatalf("first matching row %q has severity %d, classifier said %d", r.Class, r.Severity, sev)
				}
				return
			}
		}
		t.Fatalf("classifier matched %q but no row's Requires and Pattern both hold", msg)
	})
}

func indexOfRow(class string) int {
	for i, r := range kernsig.MachineChecks {
		if r.Class == class {
			return i
		}
	}
	return -1
}

// FuzzParseRASCount holds the amdgpu RAS block reader to fail-closed parsing:
// a reading is accepted only with both ue and ce present, every count it
// returns is non-negative, and it carries no key but ue, ce and de.
//
// Run it with: go test ./pkg/nodetelemetry -run '^$' -fuzz '^FuzzParseRASCount$' -fuzztime 60s
func FuzzParseRASCount(f *testing.F) {
	f.Add("ue: 0\nce: 3\n")
	f.Add("ue: 1\nce: 0\nde: 2\n")
	f.Add("ce: 3\n")
	f.Add("ue: -1\nce: 0\n")
	f.Add("ue: 99999999999999999999\nce: 0\n")
	f.Add("ue:\nce: 0\n")
	f.Add("garbage\n:\n::\n")

	f.Fuzz(func(t *testing.T, body string) {
		counts, ok := parseRASCount(body)
		if !ok {
			return
		}
		if _, has := counts["ue"]; !has {
			t.Fatalf("accepted %q without ue", body)
		}
		if _, has := counts["ce"]; !has {
			t.Fatalf("accepted %q without ce", body)
		}
		for k, v := range counts {
			if k != "ue" && k != "ce" && k != "de" {
				t.Fatalf("accepted unexpected key %q from %q", k, body)
			}
			if v < 0 {
				t.Fatalf("accepted negative %s=%d from %q", k, v, body)
			}
		}
	})
}

// FuzzParseNvidiaMem holds the nvidia-smi memory-error CSV reader to its
// shape check: on success every row has exactly one value per queried field
// and is keyed by an address with a function number; it never panics.
//
// Run it with: go test ./pkg/nodetelemetry -run '^$' -fuzz '^FuzzParseNvidiaMem$' -fuzztime 60s
func FuzzParseNvidiaMem(f *testing.F) {
	row := "00000000:01:00.0, Enabled, 0, 0, No, No"
	for len(strings.Split(row, ",")) < len(nvidiaMemColumns) {
		row += ", 0"
	}
	f.Add(row + "\n")
	f.Add(row + "\n" + strings.Replace(row, "01:00.0", "02:00", 1) + "\n")
	f.Add("00000000:01:00.0, [N/A], [Not Supported]\n")
	f.Add("\"unterminated, quote\n")
	f.Add("")

	f.Fuzz(func(t *testing.T, out string) {
		rows, err := parseNvidiaMem([]byte(out))
		if err != nil {
			return
		}
		for addr, rec := range rows {
			if len(rec) != len(nvidiaMemColumns) {
				t.Fatalf("row %q has %d values for %d fields", addr, len(rec), len(nvidiaMemColumns))
			}
			if !strings.Contains(addr, ".") {
				t.Fatalf("address %q has no function number", addr)
			}
		}
	})
}
