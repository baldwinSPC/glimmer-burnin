package main

import (
	"testing"
	"time"
)

// #955: PSU, power-shelf, NVSwitch and CPLD firmware as manifest keys.

func TestComponentFirmwareFromTheDMTFMockups(t *testing.T) {
	r := runCfg(t, newMockBMC(t, "public-liquid-cooled-server").cfg(0, 30*time.Second))
	expect(t, r, map[string]string{
		// Bay1 is present and reports FirmwareVersion 1.00; Bay2 is absent.
		"psuFirmwareVersions": "1.00",
		// No shelf on a server; no CPLD or NVSwitch among BMC, SS and BIOS.
		"powerShelfFirmwareVersions": "n/a",
		"nvswitchFirmwareVersions":   "n/a",
		"cpldFirmwareVersions":       "n/a",
	})

	r = runCfg(t, newMockBMC(t, "public-power-shelf").cfg(0, 30*time.Second))
	expect(t, r, map[string]string{
		"psuFirmwareVersions":        "1.00",
		"powerShelfFirmwareVersions": "1.2.1",
	})

	r = runCfg(t, newMockBMC(t, "public-cooling-unit").cfg(0, 30*time.Second))
	expect(t, r, map[string]string{
		"psuFirmwareVersions":        "n/a",
		"powerShelfFirmwareVersions": "n/a",
		"nvswitchFirmwareVersions":   "n/a",
		"cpldFirmwareVersions":       "n/a",
	})
}

// A present supply that does not say its firmware makes the class n/a: the
// others alone must not certify it.
func TestASupplyWithNoFirmwareVersionIsNA(t *testing.T) {
	m := newMockBMC(t, "public-power-shelf")
	m.mutate = func(path string, _ int, doc map[string]any) {
		if path == "/redfish/v1/Chassis/PowerShelf/PowerSubsystem/PowerSupplies/Bay1" {
			delete(doc, "FirmwareVersion")
		}
	}
	r := runCfg(t, m.cfg(0, 30*time.Second))
	expect(t, r, map[string]string{"psuFirmwareVersions": "n/a", "powerShelfFirmwareVersions": "1.2.1"})
}

// Inventory entries are classed by RelatedItem first, then by the names
// NVIDIA's HGX baseboard gives them; InfoROM images are not firmware.
func TestFirmwareInventoryClassification(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	m.mutate = func(path string, _ int, doc map[string]any) {
		switch path {
		case "/redfish/v1/UpdateService/FirmwareInventory/SS":
			doc["RelatedItem"] = []any{map[string]any{"@odata.id": "/redfish/v1/Fabrics/NVLink/Switches/NVSwitch_0"}}
		case "/redfish/v1/UpdateService/FirmwareInventory/BIOS":
			doc["Name"] = "Midplane CPLD"
		}
	}
	r := runCfg(t, m.cfg(0, 30*time.Second))
	expect(t, r, map[string]string{"nvswitchFirmwareVersions": "2.50", "cpldFirmwareVersions": "P79 v1.45"})

	for _, tc := range []struct {
		id   string
		f    fwItem
		want componentClass
	}{
		{"HGX_FW_NVSwitch_0", fwItem{version: "96.10.35.00.02"}, classNVSwitch},
		{"HGX_InfoROM_NVSwitch_0", fwItem{version: "5612.0002.00.01"}, ""},
		{"CPLDMB_0", fwItem{version: "0.2.1.6"}, classCPLD},
		{"PSU_0", fwItem{version: "0202.0201.0202"}, ""},
		{"BMC", fwItem{version: "1.0"}, ""},
	} {
		if got := classifyFirmware(tc.id, tc.f); got != tc.want {
			t.Errorf("%s: class %q, want %q", tc.id, got, tc.want)
		}
	}
}
