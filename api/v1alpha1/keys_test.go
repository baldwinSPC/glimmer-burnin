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
		"burnin.glimmer.ai/cordon-owner":        AnnotationCordonOwner,
		"burnin.glimmer.ai/prior-unschedulable": AnnotationPriorUnschedulable,
		"burnin.glimmer.ai/heat-expected":       AnnotationHeatExpected,
		"burnin.glimmer.ai/failed":              DefaultFailureTaintKey,
		"burnin.glimmer.ai/failure-hold":        AnnotationFailureHold,
		"burnin.glimmer.ai/release-hold":        AnnotationReleaseHold,
		"burnin.glimmer.ai/bmc-credential":      BMCCredentialLabel,
		"burnin.glimmer.ai/scale-up-domain":     LabelScaleUpDomain,
		"burnin.glimmer.ai/fabric-rails":        AnnotationFabricRails,
		"burnin.glimmer.ai/power-feeds":         AnnotationPowerFeeds,
		"burnin.glimmer.ai/requalify":           LabelRequalify,
		"burnin.glimmer.ai/power-watts":         AnnotationNodePowerWatts,
		"burnin.glimmer.ai/loaded-since":        AnnotationLoadedSince,
		"burnin.glimmer.ai/tray":                LabelTray,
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
