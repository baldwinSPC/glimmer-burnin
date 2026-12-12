package contract

import (
	"strings"
	"testing"
)

func TestMessageSizeTokenIsCanonicalAndRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		bytes int64
		tok   string
	}{
		{1, "1B"}, {8, "8B"}, {512, "512B"},
		{1 << 10, "1KiB"}, {64 << 10, "64KiB"}, {512 << 10, "512KiB"},
		{1 << 20, "1MiB"}, {256 << 20, "256MiB"},
		{1 << 30, "1GiB"}, {4 << 30, "4GiB"},
	} {
		got, ok := MessageSizeToken(tc.bytes)
		if !ok || got != tc.tok {
			t.Errorf("MessageSizeToken(%d) = %q, %v; want %q", tc.bytes, got, ok, tc.tok)
		}
		back, ok := ParseMessageSizeToken(tc.tok)
		if !ok || back != tc.bytes {
			t.Errorf("ParseMessageSizeToken(%q) = %d, %v; want %d", tc.tok, back, ok, tc.bytes)
		}
	}
}

// One size, one name. A second spelling would register the same point twice,
// and a threshold on one spelling would fail closed against a run that emitted
// the other.
func TestNonCanonicalAndUnboundedSizesHaveNoToken(t *testing.T) {
	for _, b := range []int64{0, -8, 3, 1000, 1536, 8 << 30, 1 << 40} {
		if tok, ok := MessageSizeToken(b); ok {
			t.Errorf("MessageSizeToken(%d) = %q; want no token (not a bounded power of two)", b, tok)
		}
	}
	for _, tok := range []string{"", "B", "0B", "1024B", "2048KiB", "01KiB", "1kib", "1KB", "3B", "8GiB", "+1B", "1 KiB"} {
		if b, ok := ParseMessageSizeToken(tok); ok {
			t.Errorf("ParseMessageSizeToken(%q) = %d; want refused as non-canonical", tok, b)
		}
	}
}

// Each family is BOUNDED: every registered name becomes a Prometheus series, so
// the number of members is a cardinality budget, not a detail.
func TestEveryFamilyIsBounded(t *testing.T) {
	members := 0
	for b := MinSweepMessageBytes; b <= MaxSweepMessageBytes; b *= 2 {
		if _, ok := MessageSizeToken(b); !ok {
			t.Fatalf("power of two %d inside the bounds has no token", b)
		}
		members++
	}
	if members != 33 {
		t.Errorf("each family has %d members; the bound was set at 33 — widening it is a cardinality decision, make it deliberately", members)
	}
}

// A family member must answer every registry question exactly as a
// hand-registered name would, and must pass the same self-consistency checks
// TestRegistryIsSelfConsistent applies to the fixed names.
func TestFamilyMembersAreRegistered(t *testing.T) {
	for _, f := range Families() {
		if f.Template.Description == "" || f.Template.Aggregation == AggUnspecified ||
			f.Template.ThresholdUse == ThresholdUseUnspecified {
			t.Errorf("family %s is missing a Description, Aggregation or ThresholdUse", f.Template.Name)
		}
		for b := MinSweepMessageBytes; b <= MaxSweepMessageBytes; b *= 2 {
			name, ok := f.Member(b)
			if !ok {
				t.Fatalf("%s has no member for %d bytes", f.Template.Name, b)
			}
			m, ok := Lookup(name)
			if !ok {
				t.Errorf("%s is a member of %s but Lookup does not find it", name, f.Template.Name)
				continue
			}
			if m.Name != name {
				t.Errorf("Lookup(%q).Name = %q", name, m.Name)
			}
			if got := UnitOf(name); got != m.Unit {
				t.Errorf("%s declares unit %q by name but the family says %q", name, got, m.Unit)
			}
			if err := ValidateMetricName(name); err != nil {
				t.Errorf("%s fails its own validation: %v", name, err)
			}
			if AggregationFor(name) != f.Template.Aggregation || CombinationFor(name) != f.Template.Combination {
				t.Errorf("%s does not aggregate/combine as its family declares", name)
			}
			if SafeToThresholdOn(name) != f.Template.SafeToThresholdOn() {
				t.Errorf("SafeToThresholdOn(%s) disagrees with its family", name)
			}
		}
	}
}

func TestFamiliesMatchOnlyBoundedCanonicalSizes(t *testing.T) {
	for _, name := range []string{
		"bandwidthAt1024BGbps",   // non-canonical spelling of 1 KiB
		"bandwidthAt1000BGbps",   // not a power of two
		"bandwidthAt8GiBGbps",    // past the bound
		"bandwidthAtGbps",        // no size at all
		"bandwidthAt64KiBGBs",    // right size, wrong family unit
		"busBandwidthAt1MiBGbps", // ditto
		"latencyAt64KiBMs",
	} {
		if _, ok := Lookup(name); ok {
			t.Errorf("Lookup(%q) found a registration; only canonical bounded members of a family are registered", name)
		}
	}
	// And the family members do not leak into Registered(), which lists the
	// fixed names a consumer reviews one by one.
	for _, name := range Registered() {
		for _, f := range Families() {
			if f.match(name) {
				t.Errorf("Registered() contains family member %q", name)
			}
		}
	}
}

// No fixed name may also be a family member: the two would answer for the
// same name, and the fixed entry silently wins.
func TestNoFixedNameShadowsAFamily(t *testing.T) {
	for name := range registry {
		for _, f := range families {
			if f.match(name) {
				t.Errorf("registry entry %q is also a member of %s", name, f.Template.Name)
			}
		}
	}
	for _, f := range families {
		if !strings.HasSuffix(f.Template.Name, f.Suffix) || !strings.HasPrefix(f.Template.Name, f.Prefix) {
			t.Errorf("family %+v: Template.Name does not spell the family", f)
		}
		if f.Suffix != string(f.Template.Unit) {
			t.Errorf("family %s: suffix %q is not its unit %q", f.Template.Name, f.Suffix, f.Template.Unit)
		}
	}
}
