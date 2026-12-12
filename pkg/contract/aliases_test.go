package contract

import (
	"strings"
	"testing"
)

func TestMetricAliasesResolveToRegisteredCanonicalNames(t *testing.T) {
	if len(metricAliases) == 0 {
		t.Fatal("no aliases registered")
	}
	for alias, canonical := range metricAliases {
		if _, registered := registry[alias]; registered {
			t.Errorf("alias %q is itself a registered name; resolving it would change what that name means", alias)
		}
		m, ok := registry[canonical]
		if !ok {
			t.Errorf("alias %q resolves to %q, which is not registered", alias, canonical)
			continue
		}
		if IsMetricAlias(canonical) {
			t.Errorf("alias %q resolves to another alias %q; aliases do not chain", alias, canonical)
		}
		if err := ValidateMetricName(alias); err != nil {
			t.Errorf("alias %q breaks the naming grammar: %v", alias, err)
		}
		if got := UnitOf(alias); got != m.Unit {
			t.Errorf("alias %q declares unit %q but %q is registered in %q", alias, got, canonical, m.Unit)
		}
	}
}

func TestMetricAliasesAreVendorNeutral(t *testing.T) {
	for alias := range metricAliases {
		lower := strings.ToLower(alias)
		for _, vendorish := range []string{"nvml", "xid", "gpu", "cuda", "dcgm", "rocm", "amdgpu", "smclock", "nvlink"} {
			if strings.Contains(lower, vendorish) {
				t.Errorf("alias %q contains %q, which is the vendor shape the alias exists to avoid", alias, vendorish)
			}
		}
	}
}

// The issue that asked for these named three names; each must have an alias.
func TestTheNamedNVMLShapedMetricsHaveAliases(t *testing.T) {
	for _, canonical := range []string{"smClockMHz", "xidEvents", "nvmlUnsupported"} {
		if len(AliasesOf(canonical)) == 0 {
			t.Errorf("%q has no vendor-neutral alias", canonical)
		}
	}
}

func TestRegistryLookupsTreatAnAliasAsItsCanonicalName(t *testing.T) {
	for alias, canonical := range metricAliases {
		m, ok := Lookup(alias)
		if !ok || m.Name != canonical {
			t.Errorf("Lookup(%q) = %q, %v; want %q", alias, m.Name, ok, canonical)
		}
		if AggregationFor(alias) != AggregationFor(canonical) {
			t.Errorf("AggregationFor(%q) differs from %q", alias, canonical)
		}
		if CombinationFor(alias) != CombinationFor(canonical) {
			t.Errorf("CombinationFor(%q) differs from %q", alias, canonical)
		}
		if SafeToThresholdOn(alias) != SafeToThresholdOn(canonical) {
			t.Errorf("SafeToThresholdOn(%q) differs from %q", alias, canonical)
		}
		if MayBeUnmeasurable(alias) != MayBeUnmeasurable(canonical) {
			t.Errorf("MayBeUnmeasurable(%q) differs from %q", alias, canonical)
		}
	}
	// Old names keep working, and are not aliases.
	if ResolveMetric("smClockMHz") != "smClockMHz" || IsMetricAlias("smClockMHz") {
		t.Error("a canonical name must resolve to itself")
	}
	if ResolveMetric("someThirdPartyMetric") != "someThirdPartyMetric" {
		t.Error("an unregistered name must pass through unchanged")
	}
}

func TestMeasuredKey(t *testing.T) {
	metrics := map[string]string{"smClockMHz": "1980"}
	if got := MeasuredKey("coreClockMHz", metrics, nil); got != "smClockMHz" {
		t.Errorf("alias not reported under its own name: key = %q, want smClockMHz", got)
	}
	if got := MeasuredKey("smClockMHz", metrics, nil); got != "smClockMHz" {
		t.Errorf("canonical name: key = %q", got)
	}
	// A result that does carry the alias's own name (a third-party runner that
	// happens to use it) is read as written.
	both := map[string]string{"coreClockMHz": "1", "smClockMHz": "2"}
	if got := MeasuredKey("coreClockMHz", both, nil); got != "coreClockMHz" {
		t.Errorf("reported alias: key = %q, want coreClockMHz", got)
	}
	if got := MeasuredKey("acceleratorTempC", nil, map[string]bool{"gpuTempC": true}); got != "gpuTempC" {
		t.Errorf("unmeasurable canonical: key = %q, want gpuTempC", got)
	}
}
