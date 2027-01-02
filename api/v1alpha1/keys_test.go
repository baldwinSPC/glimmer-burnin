package v1alpha1

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// exportedKeys is every key this package exports, by its default value. With
// no domain configured they must be byte-identical to the constants they
// replaced: other tools (a control plane's drain hold, kubectl selectors in
// runbooks) match on these strings.
func exportedKeys() map[string]func() string {
	return map[string]func() string{
		"burnin.glimmer.ai/cordon-owner":        AnnotationCordonOwnerKey,
		"burnin.glimmer.ai/prior-unschedulable": AnnotationPriorUnschedulableKey,
		"burnin.glimmer.ai/heat-expected":       AnnotationHeatExpectedKey,
		"burnin.glimmer.ai/failed":              FailureTaintKey,
		"burnin.glimmer.ai/failure-hold":        AnnotationFailureHoldKey,
		"burnin.glimmer.ai/release-hold":        AnnotationReleaseHoldKey,
		"burnin.glimmer.ai/bmc-credential":      BMCCredentialLabelKey,
		"burnin.glimmer.ai/scale-up-domain":     LabelScaleUpDomainKey,
		"burnin.glimmer.ai/fabric-rails":        AnnotationFabricRailsKey,
		"burnin.glimmer.ai/power-feeds":         AnnotationPowerFeedsKey,
		"burnin.glimmer.ai/requalify":           LabelRequalifyKey,
		"burnin.glimmer.ai/expected-gpu-count":  LabelExpectedGPUCountKey,
		"burnin.glimmer.ai/power-watts":         AnnotationNodePowerWattsKey,
		"burnin.glimmer.ai/loaded-since":        AnnotationLoadedSinceKey,
		"burnin.glimmer.ai/load-percent":        AnnotationLoadPercentKey,
		"burnin.glimmer.ai/tray":                LabelTrayKey,
	}
}

func TestExportedKeysDefaultUnchanged(t *testing.T) {
	for want, f := range exportedKeys() {
		if got := f(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if FinalizerCordonCleanup != "burnin.glimmer.ai/cordon-cleanup" || GroupVersion.Group != "burnin.glimmer.ai" {
		t.Errorf("fixed names moved: %q %q", FinalizerCordonCleanup, GroupVersion.Group)
	}
}

// A configured domain moves every key, and neither the finalizer on this
// project's own kind nor the API group.
func TestExportedKeysFollowTheDomain(t *testing.T) {
	if err := identity.SetDomain("acme.example"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = identity.SetDomain("") })
	for def, f := range exportedKeys() {
		want := "burnin.acme.example/" + def[len("burnin.glimmer.ai/"):]
		if got := f(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if FinalizerCordonCleanup != "burnin.glimmer.ai/cordon-cleanup" || GroupVersion.Group != "burnin.glimmer.ai" {
		t.Errorf("fixed names moved: %q %q", FinalizerCordonCleanup, GroupVersion.Group)
	}
}

// The deprecated constants importers still compile against are exactly what
// their functions return under the default domain.
func TestDeprecatedConstantsMatchTheDefaultDomain(t *testing.T) {
	if identity.Domain() != identity.DefaultDomain {
		t.Fatalf("domain is %q", identity.Domain())
	}
	//nolint:staticcheck // the deprecated constants are what this checks
	for c, f := range map[string]func() string{
		AnnotationCordonOwner:        AnnotationCordonOwnerKey,
		AnnotationFabricRails:        AnnotationFabricRailsKey,
		AnnotationFailureHold:        AnnotationFailureHoldKey,
		AnnotationHeatExpected:       AnnotationHeatExpectedKey,
		AnnotationLoadedSince:        AnnotationLoadedSinceKey,
		AnnotationLoadPercent:        AnnotationLoadPercentKey,
		AnnotationNodePowerWatts:     AnnotationNodePowerWattsKey,
		AnnotationPowerFeeds:         AnnotationPowerFeedsKey,
		AnnotationPriorUnschedulable: AnnotationPriorUnschedulableKey,
		AnnotationReleaseHold:        AnnotationReleaseHoldKey,
		BMCCredentialLabel:           BMCCredentialLabelKey,
		DefaultFailureTaintKey:       FailureTaintKey,
		LabelRequalify:               LabelRequalifyKey,
		LabelScaleUpDomain:           LabelScaleUpDomainKey,
		LabelTray:                    LabelTrayKey,
	} {
		if got := f(); got != c {
			t.Errorf("constant %q, function %q", c, got)
		}
	}
}
