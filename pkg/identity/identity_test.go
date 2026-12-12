package identity

import (
	"testing"
)

// withDomain sets the label domain for one test and restores the default
// after it. Tests that call it must not run in parallel.
func withDomain(t *testing.T, d string) {
	t.Helper()
	if err := SetDomain(d); err != nil {
		t.Fatalf("SetDomain(%q): %v", d, err)
	}
	t.Cleanup(func() { _ = SetDomain("") })
}

// An existing install sets nothing and must get exactly the keys it always had.
func TestDefaultKeysAreUnchanged(t *testing.T) {
	if got := Domain(); got != "glimmer.ai" {
		t.Fatalf("default domain %q", got)
	}
	for got, want := range map[string]string{
		Key("cordon-owner"):   "burnin.glimmer.ai/cordon-owner",
		Key("heat-expected"):  "burnin.glimmer.ai/heat-expected",
		Key(""):               "burnin.glimmer.ai/",
		NodeLabel("hw-class"): "glimmer.ai/hw-class",
		NodeLabel("gpu-arch"): "glimmer.ai/gpu-arch",
		OwnDomain(Domain()):   "burnin.glimmer.ai",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestConfiguredDomain(t *testing.T) {
	withDomain(t, "acme.example")
	for got, want := range map[string]string{
		Key("cordon-owner"):          "burnin.acme.example/cordon-owner",
		NodeLabel("hw-class"):        "acme.example/hw-class",
		NodeLabel("interconnect"):    "acme.example/interconnect",
		OwnDomain(Domain()):          "burnin.acme.example",
		APIGroup + "/cordon-cleanup": "burnin.glimmer.ai/cordon-cleanup",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if !IsOwnDomain("burnin.acme.example") || !IsOwnDomain("x.burnin.acme.example") {
		t.Error("own domain not recognised")
	}
	if IsOwnDomain("burnin.glimmer.ai") {
		t.Error("the default domain is not this install's own once another is configured")
	}
	if !IsPlatformDomain("acme.example") || !IsPlatformDomain("burnin.acme.example") || IsPlatformDomain("notacme.example") {
		t.Error("platform domain matching is wrong")
	}
}

func TestSetDomainRefusesWhatCannotPrefixAKey(t *testing.T) {
	t.Cleanup(func() { _ = SetDomain("") })
	for _, d := range []string{"Acme.example", "acme", "acme_corp.example", "-acme.example", "acme.example/", "a..b"} {
		if err := SetDomain(d); err == nil {
			t.Errorf("SetDomain(%q) accepted", d)
		}
		if Domain() != DefaultDomain {
			t.Fatalf("a refused domain changed the setting to %q", Domain())
		}
	}
	if err := SetDomain(""); err != nil || Domain() != DefaultDomain {
		t.Errorf("empty must restore the default: %v %q", err, Domain())
	}
}
