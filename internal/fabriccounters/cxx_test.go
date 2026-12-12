// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package fabriccounters

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// nccl-rocm is a C++ runner and cannot carry the stamped Go copy, so its
// reader (runners/nccl-rocm/fabric_counters.h) is a second implementation.
// What decides a verdict is held to this package here: the error-counter set,
// and the names it emits. Drift in either would make the same link pass under
// nccl-rocm and fail under nccl.
const cxxHeader = "../../runners/nccl-rocm/fabric_counters.h"

func TestCxxReaderErrorCountersMatchGo(t *testing.T) {
	src, err := os.ReadFile(cxxHeader)
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "static const std::vector<std::string> k = {")
	if start < 0 {
		t.Fatalf("%s: the ErrorCounters list moved; update this test with it", cxxHeader)
	}
	end := strings.Index(body[start:], "};")
	var got []string
	for _, m := range regexp.MustCompile(`"([a-z_0-9]+)"`).FindAllStringSubmatch(body[start:start+end], -1) {
		got = append(got, m[1])
	}
	want := FabricErrorCounters()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s ErrorCounters = %v\nGo FabricErrorCounters() = %v", cxxHeader, got, want)
	}
	if !sort.StringsAreSorted(got) {
		t.Errorf("%s ErrorCounters must stay sorted: it is searched with std::binary_search", cxxHeader)
	}
}

func TestCxxReaderEmitsOnlyNamesGoEmits(t *testing.T) {
	cxx, err := os.ReadFile(cxxHeader)
	if err != nil {
		t.Fatal(err)
	}
	goSrc, err := os.ReadFile("fabriccounters.go")
	if err != nil {
		t.Fatal(err)
	}
	goNames := map[string]bool{}
	for _, m := range regexp.MustCompile(`"((?:server)?[fF]abric[A-Za-z]+)"`).FindAllStringSubmatch(string(goSrc), -1) {
		goNames[m[1]] = true
	}
	found := 0
	for _, m := range regexp.MustCompile(`"((?:server)?[fF]abric[A-Za-z]+)=`).FindAllStringSubmatch(string(cxx), -1) {
		found++
		if !goNames[m[1]] {
			t.Errorf("%s emits %q, which the Go reader never emits", cxxHeader, m[1])
		}
	}
	if found < 5 {
		t.Fatalf("found only %d metric names in %s; the pattern no longer matches it", found, cxxHeader)
	}
}
