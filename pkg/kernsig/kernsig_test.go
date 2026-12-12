// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package kernsig

import (
	"regexp"
	"strings"
	"testing"
)

// Every pattern must be valid RE2 and stay inside the subset C++ std::regex
// (ECMAScript) reads the same way. The generated header is compiled in a
// container build nobody runs on a laptop, so the subset is enforced here.
func TestPatternsAreInTheSharedSubset(t *testing.T) {
	pats := []string{XidLine, AMDGPUDevice}
	for _, r := range AMDGPUs {
		pats = append(pats, r.Pattern)
	}
	for _, p := range pats {
		if _, err := regexp.Compile(p); err != nil {
			t.Errorf("pattern %q does not compile: %v", p, err)
		}
		if strings.Contains(p, "`") {
			t.Errorf("pattern %q contains a backtick; the generated Go raw string cannot hold it", p)
		}
		rest := p
		for {
			i := strings.Index(rest, "(?")
			if i < 0 {
				break
			}
			if !strings.HasPrefix(rest[i:], "(?:") {
				t.Errorf("pattern %q uses a group form ECMAScript does not share: %q", p, rest[i:i+3])
			}
			rest = rest[i+2:]
		}
		for _, bad := range []string{`\A`, `\z`, `\pL`, `[[:`, `\Q`} {
			if strings.Contains(p, bad) {
				t.Errorf("pattern %q uses %s, which is not shared", p, bad)
			}
		}
	}
}

func TestEveryRowHasClassAndSource(t *testing.T) {
	seen := map[int]bool{}
	for _, x := range Xids {
		if x.Class == "" || x.Source == "" || seen[x.Code] {
			t.Errorf("xid row %d: empty class or source, or duplicate", x.Code)
		}
		seen[x.Code] = true
	}
	classes := map[string]bool{}
	for _, r := range AMDGPUs {
		if r.Class == "" || r.Pattern == "" || r.Source == "" || classes[r.Class] {
			t.Errorf("amdgpu row %q: empty field or duplicate class", r.Class)
		}
		classes[r.Class] = true
	}
}
