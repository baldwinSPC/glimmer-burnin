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

// #685: the link metrics are registered under fabric-neutral names, and the
// InfiniBand names they replaced are deprecated aliases. No registered name is
// InfiniBand-named any more.
func TestNoRegisteredMetricIsInfiniBandNamed(t *testing.T) {
	for name := range registry {
		if strings.HasPrefix(name, "ib") && len(name) > 2 && name[2] >= 'A' && name[2] <= 'Z' {
			t.Errorf("%q is registered under an InfiniBand name; register the neutral name and deprecate this one", name)
		}
	}
}

func TestDeprecatedMetricNamesResolveToRegisteredCanonicalNames(t *testing.T) {
	if len(deprecatedMetricNames) == 0 {
		t.Fatal("no deprecated names registered")
	}
	for old, canonical := range deprecatedMetricNames {
		if _, registered := registry[old]; registered {
			t.Errorf("deprecated name %q is still registered", old)
		}
		if _, neutral := metricAliases[old]; neutral {
			t.Errorf("%q is both a deprecated name and a vendor-neutral alias", old)
		}
		m, ok := registry[canonical]
		if !ok {
			t.Errorf("deprecated name %q resolves to %q, which is not registered", old, canonical)
			continue
		}
		if IsMetricAlias(canonical) {
			t.Errorf("deprecated name %q resolves to another alias %q", old, canonical)
		}
		if err := ValidateMetricName(old); err != nil {
			t.Errorf("deprecated name %q breaks the naming grammar: %v", old, err)
		}
		if got := UnitOf(old); got != m.Unit {
			t.Errorf("deprecated name %q declares unit %q but %q is registered in %q", old, got, canonical, m.Unit)
		}
		if got, ok := DeprecatedMetricReplacement(old); !ok || got != canonical {
			t.Errorf("DeprecatedMetricReplacement(%q) = %q, %v; want %q", old, got, ok, canonical)
		}
		if strings.HasPrefix(canonical, "ib") {
			t.Errorf("%q replaces %q but is still InfiniBand-named", canonical, old)
		}
	}
}

// Every link metric fingerprint-probe used to report under an ib* name keeps
// working under that name.
func TestEveryFormerInfiniBandLinkMetricIsDeprecatedNotDropped(t *testing.T) {
	for _, old := range []string{
		"ibPortCount", "ibPortsNotActive", "ibPortsNotLinkUp", "ibPortRateMinGbps", "ibPortWidthMin",
		"ibSymbolErrorsDelta", "ibSymbolErrorsTotal", "ibLinkErrorRecoveryDelta", "ibLinkDownedDelta",
		"ibPortRcvErrorsDelta",
	} {
		c, ok := DeprecatedMetricReplacement(old)
		if !ok {
			t.Errorf("%q is neither registered nor deprecated: a profile gating on it would fail closed", old)
			continue
		}
		if m, ok := Lookup(old); !ok || m.Name != c {
			t.Errorf("Lookup(%q) = %q, %v; want %q", old, m.Name, ok, c)
		}
	}
}

func TestRegistryLookupsTreatAnAliasAsItsCanonicalName(t *testing.T) {
	for alias, canonical := range MetricAliases() {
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

// A deprecated name and its replacement read the same key on every shape of
// result: the current probe on an InfiniBand node (both names), the current
// probe on an Ethernet fabric (neutral only), and an image published before
// the rename (deprecated only).
func TestMeasuredKeyDeprecatedNamesBothDirections(t *testing.T) {
	const old, neutral = "ibPortsNotActive", "fabricLinkPortsNotActive"
	for _, tc := range []struct {
		name         string
		metrics      map[string]string
		unmeasurable map[string]bool
	}{
		{"both names", map[string]string{old: "1", neutral: "1"}, nil},
		{"neutral only", map[string]string{neutral: "1"}, nil},
		{"deprecated only", map[string]string{old: "1"}, nil},
		{"neutral unmeasurable", nil, map[string]bool{neutral: true}},
		{"deprecated unmeasurable", nil, map[string]bool{old: true}},
	} {
		ko := MeasuredKey(old, tc.metrics, tc.unmeasurable)
		kn := MeasuredKey(neutral, tc.metrics, tc.unmeasurable)
		_, okO := tc.metrics[ko]
		_, okN := tc.metrics[kn]
		if !(okO || tc.unmeasurable[ko]) || !(okN || tc.unmeasurable[kn]) {
			t.Errorf("%s: keys %q and %q; both must name something the result carries", tc.name, ko, kn)
		}
	}
	if got := MeasuredKey(neutral, nil, nil); got != neutral {
		t.Errorf("nothing reported: key = %q, want the canonical %q", got, neutral)
	}
	if got := MeasuredKey(old, nil, nil); got != neutral {
		t.Errorf("nothing reported: key = %q, want the canonical %q", got, neutral)
	}
	// A vendor-neutral alias does not gain the reverse fallback: a canonical
	// name never reads a result that carries only one of its neutral aliases.
	if got := MeasuredKey("smClockMHz", map[string]string{"coreClockMHz": "1"}, nil); got != "smClockMHz" {
		t.Errorf("canonical with only a neutral alias reported: key = %q, want smClockMHz", got)
	}
}
