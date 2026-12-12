// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package controller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The ceiling's ramp counts every rack in its domain together: two racks in one
// row, each well inside its own rack ramp, cannot between them step the row up
// faster than the row's ramp allows.
func TestCeilingRampAdmits(t *testing.T) {
	now := time.Unix(1750000000, 0).UTC()
	node := func(name, rack, row string, loadedAgo time.Duration) *corev1.Node {
		n := rackNode(name, rack, "")
		n.Labels["row"] = row
		n.Annotations = map[string]string{}
		if loadedAgo >= 0 {
			n.Annotations[burninv1alpha1.AnnotationCordonOwner] = "someone"
			n.Annotations[burninv1alpha1.AnnotationLoadedSince] = now.Add(-loadedAgo).Format(time.RFC3339)
		}
		return n
	}
	nodes := map[string]*corev1.Node{}
	for _, n := range []*corev1.Node{
		node("a1", "r1", "row1", time.Minute), // brought to load a minute ago
		node("a2", "r1", "row1", -1),
		node("b1", "r2", "row1", -1),
		node("b2", "r2", "row1", -1),
		node("c1", "r3", "row2", -1),
		node("old", "r3", "row1", time.Hour), // loaded long before the window
	} {
		nodes[n.Name] = n
	}
	unstamped := rackNode("held", "r2", "")
	unstamped.Labels["row"] = "row1"
	unstamped.Annotations = map[string]string{}
	unstamped.Annotations[burninv1alpha1.AnnotationCordonOwner] = "someone"
	nodes["held"] = unstamped

	ramp := func(per int32, interval int32) *burninv1alpha1.BurnInFacilityCeiling {
		return ceiling("rows", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
			s.TopologyKey = "row"
			s.RampNodesPer = &per
			s.RampIntervalSeconds = &interval
		})
	}
	loaded := map[string]bool{"a1": true, "old": true, "held": true}
	cases := []struct {
		name       string
		c          *burninv1alpha1.BurnInFacilityCeiling
		candidates []string
		admit      bool
		why        string
	}{
		{"another rack in the same row waits for the row's step", ramp(1, 300), []string{"b1"}, false,
			"row=row1 ramps at most 1 node(s)"},
		{"a second step fits a ramp of two", ramp(2, 300), []string{"b1"}, true, ""},
		{"two racks at once exceed a ramp of two", ramp(2, 300), []string{"a2", "b1"}, false, "would make 3"},
		{"another row is another domain", ramp(1, 300), []string{"c1"}, true, ""},
		{"a step older than the interval has aged out", ramp(1, 30), []string{"b1"}, true, ""},
		{"a node already loaded adds nothing", ramp(1, 300), []string{"a1"}, true, ""},
		{"no ramp configured", ceiling("none", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
			s.TopologyKey = "row"
			s.MaxLoadedNodes = i32(10)
		}), []string{"a2", "b1", "b2"}, true, ""},
		{"a domain-less ceiling ramps the whole cluster", ceiling("all", func(s *burninv1alpha1.BurnInFacilityCeilingSpec) {
			s.RampNodesPer = i32(1)
			s.RampIntervalSeconds = i32(300)
		}), []string{"c1"}, false, "the cluster ramps at most 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, why := ceilingRampAdmits(c.c, nodes, loaded, c.candidates, now)
			if ok != c.admit {
				t.Fatalf("admitted = %v (%s), want %v", ok, why, c.admit)
			}
			if !strings.Contains(why, c.why) {
				t.Errorf("reason %q does not mention %q", why, c.why)
			}
		})
	}
}
