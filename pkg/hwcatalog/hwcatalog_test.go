package hwcatalog

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// The provenance rule the whole package exists for: a value that is not
// unknown says where it came from, and a value that IS unknown carries
// nothing, so a guess can never hide behind an "unknown" tag.
func TestEveryKnownFactHasASourceAndEveryUnknownFactIsZero(t *testing.T) {
	for _, e := range All() {
		for _, f := range e.Facts() {
			switch {
			case f.Provenance.Known():
				if strings.TrimSpace(f.Source) == "" {
					t.Errorf("%s %s: %s = %q is %s but has no source", e.Key, e.Model, f.Name, f.Value, f.Provenance)
				}
			case f.Provenance == Unknown:
				if !f.Zero || f.Source != "" {
					t.Errorf("%s %s: %s is unknown but carries value %q / source %q — an unknown must be left at zero, "+
						"not filled in", e.Key, e.Model, f.Name, f.Value, f.Source)
				}
			default:
				t.Errorf("%s %s: %s has provenance %q, which is not datasheet, derived, measured or unknown",
					e.Key, e.Model, f.Name, f.Provenance)
			}
		}
	}
}

func TestEveryEntryHasIdentityAndConfirmedIDs(t *testing.T) {
	seen := map[Key]bool{}
	for _, e := range entries {
		if seen[e.Key] {
			t.Errorf("%s is catalogued twice; the second entry would be unreachable", e.Key)
		}
		seen[e.Key] = true
		if e.Vendor != VendorNVIDIA && e.Vendor != VendorAMD {
			t.Errorf("%s: vendor %04x is not one the catalog covers", e.Key, e.Vendor)
		}
		if e.Model == "" {
			t.Errorf("%s has no model", e.Key)
		}
		if len(e.IDSources) == 0 {
			t.Errorf("%s %s: no source confirms the PCI ID", e.Key, e.Model)
		}
		for _, s := range e.IDSources {
			if strings.TrimSpace(s) == "" {
				t.Errorf("%s %s: empty ID source", e.Key, e.Model)
			}
		}
		if !e.ArchTarget.Known() {
			t.Errorf("%s %s: architecture target unknown; an entry that cannot say what to compile for is not worth carrying", e.Key, e.Model)
		}
		arch := e.ArchTarget.Value
		if e.Vendor == VendorNVIDIA && !strings.HasPrefix(arch, "sm_") || e.Vendor == VendorAMD && !strings.HasPrefix(arch, "gfx") {
			t.Errorf("%s %s: architecture target %q does not match the vendor", e.Key, e.Model, arch)
		}
	}
}

// Where count, per-link rate and aggregate are all known they must agree;
// a typo in any one of three hand-entered numbers shows up here.
func TestLinkFiguresAreConsistent(t *testing.T) {
	for _, e := range All() {
		if e.LinkCount.Known() && e.LinkRateGBps.Known() && e.AggregateLinkGBps.Known() {
			if got := e.LinkCount.Value * e.LinkRateGBps.Value; got != e.AggregateLinkGBps.Value {
				t.Errorf("%s %s: %d links x %d GB/s = %d, but aggregate is %d",
					e.Key, e.Model, e.LinkCount.Value, e.LinkRateGBps.Value, got, e.AggregateLinkGBps.Value)
			}
		}
		if e.DefaultPowerW.Known() && e.MaxPowerW.Known() && e.DefaultPowerW.Value > e.MaxPowerW.Value {
			t.Errorf("%s %s: default power %d W exceeds maximum %d W", e.Key, e.Model, e.DefaultPowerW.Value, e.MaxPowerW.Value)
		}
	}
}

// The parts #766 names must all be present, under the IDs the driver and the
// PCI ID database give them.
func TestRequiredPartsArePresent(t *testing.T) {
	for _, c := range []struct {
		vendor, device uint16
		model, arch    string
	}{
		{VendorNVIDIA, 0x26b1, "RTX 6000 Ada", "sm_89"},
		{VendorNVIDIA, 0x2bb1, "RTX PRO 6000 Blackwell Workstation", "sm_120"},
		{VendorNVIDIA, 0x2bb4, "RTX PRO 6000 Blackwell Max-Q", "sm_120"},
		{VendorNVIDIA, 0x2bb5, "RTX PRO 6000 Blackwell Server", "sm_120"},
		{VendorNVIDIA, 0x2330, "H100 SXM5", "sm_90"},
		{VendorNVIDIA, 0x2331, "H100 PCIe", "sm_90"},
		{VendorNVIDIA, 0x2335, "H200", "sm_90"},
		{VendorNVIDIA, 0x2901, "B200", "sm_100"},
		{VendorNVIDIA, 0x2909, "B200", "sm_100"},
		{VendorNVIDIA, 0x3182, "B300", "sm_103"},
		{VendorNVIDIA, 0x2941, "GB200", "sm_100"},
		{VendorNVIDIA, 0x31c2, "GB300", "sm_103"},
		{VendorNVIDIA, 0x31c3, "GB300", "sm_103"},
		{VendorNVIDIA, 0x2e12, "GB10", "sm_121"},
		{VendorAMD, 0x74a1, "MI300X", "gfx942"},
		{VendorAMD, 0x74a5, "MI325X", "gfx942"},
		{VendorAMD, 0x75a0, "MI350X", "gfx950"},
		{VendorAMD, 0x75a3, "MI355X", "gfx950"},
	} {
		e, ok := Lookup(c.vendor, c.device)
		if !ok {
			t.Errorf("%04x:%04x (%s) missing", c.vendor, c.device, c.model)
			continue
		}
		if !strings.Contains(e.Model, c.model) {
			t.Errorf("%s model %q, want it to name %q", e.Key, e.Model, c.model)
		}
		if e.ArchTarget.Value != c.arch {
			t.Errorf("%s %s arch %q, want %q", e.Key, e.Model, e.ArchTarget.Value, c.arch)
		}
	}
}

// Unknown IDs are reported as unknown — including IDs one digit away from a
// catalogued part and parts of a catalogued family. Nothing is inferred.
func TestUnknownIDsAreNeverGuessed(t *testing.T) {
	for _, k := range []Key{
		{VendorNVIDIA, 0x0000},
		{VendorNVIDIA, 0x2332}, // between H100 PCIe and H200
		{VendorNVIDIA, 0x2321}, // H100 NVL: a real Hopper part, deliberately not catalogued
		{VendorNVIDIA, 0x233b}, // H200 NVL
		{VendorAMD, 0x74a2},    // MI308X: same family as MI300X
		{VendorAMD, 0x74b5},    // MI300X VF
		{0x8086, 0x0bd5},       // another vendor entirely
		{VendorAMD, 0x2330},    // an NVIDIA device ID under the wrong vendor
	} {
		if e, ok := Lookup(k.Vendor, k.Device); ok {
			t.Errorf("%s resolved to %s; an uncatalogued ID must be unknown", k, e.Model)
		}
		_, err := LookupString(fmt.Sprintf("0x%04x", k.Vendor), fmt.Sprintf("0x%04x", k.Device))
		if !errors.Is(err, ErrUnknownDevice) {
			t.Errorf("LookupString(%s) error = %v, want ErrUnknownDevice", k, err)
		}
	}
}

func TestLookupStringAcceptsTheFormsDevicesReport(t *testing.T) {
	for _, c := range []struct{ vendor, device string }{
		{"0x10de", "0x2330"}, // sysfs
		{"10DE", "2330"},     // driver README
		{"10de", "2330"},
		{" 0X10DE\n", "0x2330 "},
	} {
		e, err := LookupString(c.vendor, c.device)
		if err != nil || e.Device != 0x2330 {
			t.Errorf("LookupString(%q, %q) = %v, %v", c.vendor, c.device, e.Key, err)
		}
	}
	for _, c := range []struct{ vendor, device string }{
		{"", "2330"}, {"10de", ""}, {"nvidia", "2330"}, {"10de", "12330"}, {"0x", "2330"}, {"10de", "-1"},
	} {
		_, err := LookupString(c.vendor, c.device)
		if err == nil || errors.Is(err, ErrUnknownDevice) {
			t.Errorf("LookupString(%q, %q) error = %v, want a parse error (not unknown-device)", c.vendor, c.device, err)
		}
	}
}

func TestLookupReturnsACopy(t *testing.T) {
	e, _ := Lookup(VendorAMD, 0x74a1)
	e.IDSources[0] = "tampered"
	e.MemoryGB.Value = 1
	again, _ := Lookup(VendorAMD, 0x74a1)
	if again.IDSources[0] == "tampered" || again.MemoryGB.Value != 192 {
		t.Error("a caller's edit to a looked-up entry changed the catalog")
	}
}

func TestAllIsOrderedAndComplete(t *testing.T) {
	all := All()
	if len(all) != len(entries) {
		t.Fatalf("All() returned %d entries, catalog has %d", len(all), len(entries))
	}
	for i := 1; i < len(all); i++ {
		a, b := all[i-1].Key, all[i].Key
		if a.Vendor > b.Vendor || a.Vendor == b.Vendor && a.Device >= b.Device {
			t.Errorf("All() out of order at %s, %s", a, b)
		}
	}
}

func TestProvenanceString(t *testing.T) {
	if Unknown.String() != "unknown" || Datasheet.String() != "datasheet" {
		t.Errorf("got %q, %q", Unknown, Datasheet)
	}
	var f Fact[int]
	if f.Known() {
		t.Error("the zero Fact must be unknown")
	}
}

func TestVendorNamesAreTheContractsNames(t *testing.T) {
	for _, e := range entries {
		name := VendorName(e.Vendor)
		if name == "" {
			t.Errorf("%s: vendor %04x has no name", e.Key, e.Vendor)
		}
		if !slices.Contains(contract.AcceleratorVendors, name) {
			t.Errorf("%s: vendor name %q is not in contract.AcceleratorVendors", e.Key, name)
		}
	}
	if VendorName(0x8086) != "" {
		t.Error("a vendor the catalog does not cover was given a name")
	}
}

// sm_103 parts must say so where a reader looks: runner Dockerfiles describe
// sm_100 as covering them, which is compatibility, not their native target.
func TestSM103PartsCarryTheNativeTargetNote(t *testing.T) {
	for _, e := range All() {
		if e.ArchTarget.Value == "sm_103" && !strings.Contains(e.Notes, "native target is sm_103") {
			t.Errorf("%s %s is sm_103 but its notes do not say so", e.Key, e.Model)
		}
	}
}
