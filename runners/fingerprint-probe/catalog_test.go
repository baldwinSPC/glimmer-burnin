// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"reflect"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/internal/hwcatalogstamp"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
)

// zz_hwcatalog.go is a generated copy of pkg/hwcatalog (this runner's image
// cannot import it). The copy must be exactly what the generator writes now:
// an edited copy, or a catalog change without a restamp, fails here.
func TestTheCatalogStampMatchesTheCatalog(t *testing.T) {
	want, err := hwcatalogstamp.Render()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(hwcatalogstamp.FileName)
	if err != nil {
		t.Fatalf("%s is missing; run `go run ./hack/hwcatalogstamp` from the repository root", hwcatalogstamp.FileName)
	}
	if string(got) != string(want) {
		t.Fatalf("%s differs from pkg/hwcatalog — it was edited by hand, or the catalog changed without "+
			"a restamp. Run `go run ./hack/hwcatalogstamp` from the repository root", hwcatalogstamp.FileName)
	}
	// And the projection says what the catalog says, entry for entry.
	if len(hwCatalog) != len(hwcatalog.All()) {
		t.Errorf("stamp holds %d parts, catalog %d", len(hwCatalog), len(hwcatalog.All()))
	}
	for _, e := range hwcatalog.All() {
		p, ok := hwCatalog[e.Key.String()]
		if !ok || p.model != e.Model || (e.ArchTarget.Known() && p.arch != e.ArchTarget.Value) {
			t.Errorf("%s: stamp has %+v, catalog has %q / %q", e.Key, p, e.Model, e.ArchTarget.Value)
		}
	}
}

func TestDescribeUsesTheCatalogAndReportsUnknownIDsAsUnknown(t *testing.T) {
	devices := []device{
		{VendorID: "0x10de", DeviceID: "0x2330"},
		{VendorID: "0x10DE", DeviceID: "0x2E12"}, // sysfs case does not matter
		{VendorID: "0x10de", DeviceID: "0x2321"}, // a real Hopper part the catalog does not hold
		{VendorID: "0x1002", DeviceID: "0x74a1"},
		{VendorID: "0x1002", DeviceID: "0x74a2"}, // MI308X: same family as MI300X, not catalogued
		{VendorID: "0x10de", DeviceID: "0x2321"}, // repeated: listed once
		{VendorID: "0x8086", DeviceID: "0x0bd5"},
	}
	models, archs, unknown := describe(devices)
	wantModels := []string{"NVIDIA H100 SXM5 80GB", "NVIDIA GB10", "unknown", "AMD Instinct MI300X", "unknown", "unknown", "unknown"}
	wantArchs := []string{"sm_90", "sm_121", "unknown", "gfx942", "unknown", "unknown", "unknown"}
	wantUnknown := []string{"10de:2321", "1002:74a2", "8086:0bd5"}
	if !reflect.DeepEqual(models, wantModels) {
		t.Errorf("models = %q\nwant     %q", models, wantModels)
	}
	if !reflect.DeepEqual(archs, wantArchs) {
		t.Errorf("archs = %q\nwant    %q", archs, wantArchs)
	}
	if !reflect.DeepEqual(unknown, wantUnknown) {
		t.Errorf("uncatalogued = %q, want %q", unknown, wantUnknown)
	}
}

// The scan and the catalog together, from a sysfs fixture: the lists line up
// with pciAddresses position for position.
func TestScannedDevicesAreDescribedInSlotOrder(t *testing.T) {
	root := fixture(t, []fixtureDevice{
		{addr: "0000:02:00.0", class: "0x030200", vendor: "0x10de", device: "0x2901", driver: "nvidia"},
		{addr: "0000:01:00.0", class: "0x120000", vendor: "0x1002", device: "0x75a3", driver: "amdgpu"},
	})
	devs := scanPCI(root)
	if len(devs) != 2 {
		t.Fatalf("scanned %d devices, want 2: %+v", len(devs), devs)
	}
	models, archs, unknown := describe(devs)
	if !reflect.DeepEqual(models, []string{"AMD Instinct MI355X", "NVIDIA B200"}) ||
		!reflect.DeepEqual(archs, []string{"gfx950", "sm_100"}) || len(unknown) != 0 {
		t.Errorf("got %q %q %q", models, archs, unknown)
	}
}
