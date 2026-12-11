// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// THE TWO-LANGUAGE TABLE GUARD. The kernel-log pattern table exists twice —
// kmwPatterns in hack/runnerlib/runnerlib.go.src (Go runners) and kPatterns in
// each kmsg/kmsg_watch.h (the C++ soak family) — because a C++ runner cannot
// import Go. Both feed the SAME registered metrics, so a row edited in one
// language only is two sources of one metric disagreeing about identical
// hardware. This test compares the rows literally; the behavioural half is
// testdata/kmsg/expected.tsv, asserted by host-health's Go test and by
// kmsg_watch_test.cc.

type kmsgRow struct{ class, severity, counters, re string }

var goRowRe = regexp.MustCompile("(?m)^\tkmwRow\\(\"([^\"]+)\", \"([^\"]+)\", `([^`]*)`((?:, \"[^\"]+\")+)\\),$")
var cppRowRe = regexp.MustCompile(`(?m)^    \{"([^"]+)", "([^"]+)", "([^"]*)", R"RE\((.*)\)RE"\},$`)

func TestCppKmsgTableMatchesTheGoTableRowForRow(t *testing.T) {
	src, err := os.ReadFile(runnerlibSrc)
	if err != nil {
		t.Fatal(err)
	}
	var goRows []kmsgRow
	for _, m := range goRowRe.FindAllStringSubmatch(string(src), -1) {
		var cs []string
		for _, c := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[4], -1) {
			cs = append(cs, c[1])
		}
		goRows = append(goRows, kmsgRow{m[1], m[2], strings.Join(cs, ","), m[3]})
	}
	if len(goRows) < 20 {
		t.Fatalf("parsed only %d Go rows; the guard's pattern no longer matches the table's shape", len(goRows))
	}
	goCounters := counterList(t, string(src), regexp.MustCompile(`(?s)var kmwCounters = \[\]string\{(.*?)\n\}`))

	headers := []string{
		"thermal-soak", "gpu-burn", "power-swing", "thermal-soak-rocm", "gpu-burn-rocm",
	}
	var first string
	for _, dir := range headers {
		raw, err := os.ReadFile(dir + "/kmsg/kmsg_watch.h")
		if err != nil {
			t.Fatal(err)
		}
		h := string(raw)
		if first == "" {
			first = h
		} else if h != first {
			t.Errorf("%s/kmsg/kmsg_watch.h differs from thermal-soak's copy; the five are byte-identical", dir)
		}
		var cppRows []kmsgRow
		for _, m := range cppRowRe.FindAllStringSubmatch(h, -1) {
			cppRows = append(cppRows, kmsgRow{m[1], m[2], m[3], m[4]})
		}
		if !reflect.DeepEqual(goRows, cppRows) {
			t.Errorf("%s: the C++ pattern table differs from kmwPatterns in %s. Edit both together.\nGo rows: %d, C++ rows: %d",
				dir, runnerlibSrc, len(goRows), len(cppRows))
			for i := 0; i < len(goRows) && i < len(cppRows); i++ {
				if goRows[i] != cppRows[i] {
					t.Errorf("first difference at row %d:\n  go : %+v\n  c++: %+v", i, goRows[i], cppRows[i])
					break
				}
			}
		}
		cppCounters := counterList(t, h, regexp.MustCompile(`(?s)static const std::vector<std::string> names = \{(.*?)\};`))
		if !reflect.DeepEqual(goCounters, cppCounters) {
			t.Errorf("%s: counter list differs: go %v, c++ %v", dir, goCounters, cppCounters)
		}
	}
}

func counterList(t *testing.T, src string, re *regexp.Regexp) []string {
	t.Helper()
	m := re.FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("counter list not found with %s", re)
	}
	var out []string
	for _, c := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
		out = append(out, c[1])
	}
	return out
}
