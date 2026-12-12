package verdict

import (
	"reflect"
	"testing"
)

func TestNodesWithoutEvidence(t *testing.T) {
	req := func(passed bool, nodes ...string) Evidence {
		return Evidence{Required: true, Passed: passed, Nodes: nodes}
	}
	opt := func(passed bool, nodes ...string) Evidence {
		return Evidence{Required: false, Passed: passed, Nodes: nodes}
	}

	rows := []struct {
		name    string
		targets []string
		results []Evidence
		minimum int
		want    []string
	}{
		{"all required skipped", []string{"a"}, []Evidence{req(false, "a"), req(false, "a")}, 0, []string{"a"}},
		{"no results at all", []string{"a", "b"}, nil, 0, []string{"a", "b"}},
		{"one required pass", []string{"a"}, []Evidence{req(true, "a"), req(false, "a")}, 0, nil},
		{"per node: b skipped everything", []string{"a", "b"}, []Evidence{req(true, "a"), req(false, "b")}, 0, []string{"b"}},
		{"a pair pass is evidence for both ends", []string{"a", "b"}, []Evidence{req(true, "a", "b")}, 0, nil},
		{"an optional pass is not evidence", []string{"a"}, []Evidence{opt(true, "a"), req(false, "a")}, 0, []string{"a"}},
		{"an all-optional profile", []string{"a"}, []Evidence{opt(true, "a")}, 0, []string{"a"}},
		{"minimum 2, one pass", []string{"a"}, []Evidence{req(true, "a"), req(false, "a")}, 2, []string{"a"}},
		{"minimum 2, two passes", []string{"a"}, []Evidence{req(true, "a"), req(true, "a")}, 2, nil},
		{"minimum below one is one", []string{"a"}, []Evidence{req(false, "a")}, -3, []string{"a"}},
		{"duplicate targets are reported once", []string{"a", "a"}, nil, 0, []string{"a"}},
	}
	for _, r := range rows {
		if got := NodesWithoutEvidence(r.targets, r.results, r.minimum); !reflect.DeepEqual(got, r.want) {
			t.Errorf("%s: got %v, want %v", r.name, got, r.want)
		}
	}
}
