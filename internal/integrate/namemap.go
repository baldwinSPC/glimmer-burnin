// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// NameMap maps an envelope's node name to the name of the object in the target
// system, for fleets where the two differ (a short hostname against an FQDN, a
// Kubernetes node against a DCIM device).
type NameMap map[string]string

// ParseNameMap reads one "NODE TARGET" pair per line, whitespace-separated.
// Blank lines and lines starting with # are ignored. A node named twice, or two
// nodes mapped to one target, is an error: either would write one record from
// two verdicts.
func ParseNameMap(r io.Reader) (NameMap, error) {
	m := NameMap{}
	targets := map[string]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("name map line %d: want \"NODE TARGET\", got %q", n, line)
		}
		if _, dup := m[f[0]]; dup {
			return nil, fmt.Errorf("name map line %d: node %q mapped twice", n, f[0])
		}
		if other, dup := targets[f[1]]; dup {
			return nil, fmt.Errorf("name map line %d: %q and %q both map to %q", n, other, f[0], f[1])
		}
		m[f[0]], targets[f[1]] = f[1], f[0]
	}
	return m, sc.Err()
}

// Apply renames verdicts to their target names. A node with no entry keeps its
// own name. It fails if the result would send two verdicts to one object — for
// example a mapped node and an unmapped one whose name equals the mapped target.
func (m NameMap) Apply(vs map[string]NodeVerdict) (map[string]NodeVerdict, error) {
	out := make(map[string]NodeVerdict, len(vs))
	from := map[string]string{}
	for node, v := range vs {
		target := node
		if t, ok := m[node]; ok {
			target = t
		}
		if other, dup := from[target]; dup {
			return nil, fmt.Errorf("nodes %q and %q both resolve to %q", other, node, target)
		}
		from[target] = node
		v.Node = target
		out[target] = v
	}
	return out, nil
}
