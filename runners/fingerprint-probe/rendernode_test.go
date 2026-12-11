package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Synthetic sysfs trees, because the two cases that matter cannot both be
// obtained from one machine: a GB10 supplies the display-class-accelerator, and
// only a server baseboard supplies the display-only VGA that made excluding the
// class look correct in the first place.
//
// The GB10 numbers here are MEASURED (2026-08-17, spark-043a): 000f:01:00.0,
// class 0x030000, vendor 0x10de, device 0x2e12, driver nvidia, drm/{card0,
// renderD128}. The ASPEED entry is constructed from its published IDs and the
// property under test — a display-only DRM driver declares no DRIVER_RENDER and
// therefore gets no renderD node.
func writeDev(t *testing.T, root, addr string, files map[string]string, drm []string, driver string) {
	t.Helper()
	dir := filepath.Join(root, "bus", "pci", "devices", addr)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if drm != nil {
		if err := os.MkdirAll(filepath.Join(dir, "drm"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, n := range drm {
			if err := os.MkdirAll(filepath.Join(dir, "drm", n), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if driver != "" {
		target := filepath.Join(root, "bus", "pci", "drivers", driver)
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "driver")); err != nil {
			t.Fatal(err)
		}
	}
}

func gb10(t *testing.T, root string) {
	writeDev(t, root, "000f:01:00.0", map[string]string{
		"class": "0x030000", "vendor": "0x10de", "device": "0x2e12",
	}, []string{"card0", "renderD128"}, "nvidia")
}

func aspeedBMC(t *testing.T, root string) {
	// Display-only: card0 and NO render node. This is the false positive the
	// old VGA exclusion existed to prevent, and it must stay prevented.
	writeDev(t, root, "0000:03:00.0", map[string]string{
		"class": "0x030000", "vendor": "0x1a03", "device": "0x2000",
	}, []string{"card0"}, "ast")
}

// TestAGB10CountsDespiteBeingVGAClass is the defect from #380.
//
// The runner reported acceleratorCount=0 on both Sparks while compute-smoke
// measured 104 TFLOPS on the same nodes in the same run, and the sample's own
// `acceleratorCount >= 1` turned that into a Fail — which is never retried.
func TestAGB10CountsDespiteBeingVGAClass(t *testing.T) {
	root := t.TempDir()
	gb10(t, root)

	res := scan(root)
	if len(res.Devices) != 1 {
		t.Fatalf("got %d accelerators, want 1 — a GB10 is class 0x030000 and is still an "+
			"accelerator; it has a DRM render node", len(res.Devices))
	}
	if len(res.Ambiguous) != 0 {
		t.Errorf("Ambiguous = %v, want none: a render node settles the question", res.Ambiguous)
	}
	if got := res.Devices[0].Vendor; got != "nvidia" {
		t.Errorf("Vendor = %q, want nvidia", got)
	}
}

// TestADisplayOnlyVGAIsStillNotAnAccelerator keeps the original protection.
//
// Widening to VGA outright — the obvious one-line fix — would count a server
// baseboard's display adapter on every x86 node in a fleet. A false POSITIVE is
// worse than the false negative it replaces: it certifies capacity that is not
// there, where the false negative at least fails loudly.
func TestADisplayOnlyVGAIsStillNotAnAccelerator(t *testing.T) {
	root := t.TempDir()
	aspeedBMC(t, root)

	res := scan(root)
	if len(res.Devices) != 0 {
		t.Errorf("got %d accelerators, want 0 — an ASPEED display adapter has drm/card0 and "+
			"no render node, so it computes nothing", len(res.Devices))
	}
	// It is NOT ambiguous either: ASPEED is not a vendor this project has a
	// name for, so there is nothing to be uncertain about.
	if len(res.Ambiguous) != 0 {
		t.Errorf("Ambiguous = %v, want none: an unknown-vendor display adapter is simply "+
			"not an accelerator", res.Ambiguous)
	}
}

// TestABMCBesideAGPUCountsExactlyOne is the mixed case a real x86 GPU node has.
func TestABMCBesideAGPUCountsExactlyOne(t *testing.T) {
	root := t.TempDir()
	gb10(t, root)
	aspeedBMC(t, root)

	res := scan(root)
	if len(res.Devices) != 1 {
		t.Fatalf("got %d accelerators, want exactly 1", len(res.Devices))
	}
	if res.Devices[0].PCIAddress != "000f:01:00.0" {
		t.Errorf("counted %s, want the GPU", res.Devices[0].PCIAddress)
	}
}

// TestAnAcceleratorVendorWithNoRenderNodeIsUnmeasurable is the (E) half.
//
// An NVIDIA display-class device with no render node is either a display
// adapter or a GPU whose driver never bound. sysfs cannot say which, and both
// answers are a number — too low if it was a GPU, too high if it was not. So
// the COUNT becomes unmeasurable rather than a guess, which is the same rule
// the `n/a` sentinel exists for everywhere else in this project.
func TestAnAcceleratorVendorWithNoRenderNodeIsUnmeasurable(t *testing.T) {
	root := t.TempDir()
	writeDev(t, root, "0000:65:00.0", map[string]string{
		"class": "0x030000", "vendor": "0x10de", "device": "0x2230",
	}, []string{"card0"}, "")

	res := scan(root)
	if len(res.Ambiguous) != 1 {
		t.Fatalf("Ambiguous = %d, want 1: an NVIDIA display-class device with no render node "+
			"cannot be classified from sysfs", len(res.Ambiguous))
	}
	if len(res.Devices) != 0 {
		t.Errorf("Devices = %d, want 0: an unclassifiable device must not be COUNTED as one, "+
			"which would be the guess in the other direction", len(res.Devices))
	}
}

// TestAnUnambiguousAcceleratorClassNeedsNoRenderNode.
//
// A datacenter part at class 0x0302 or 0x1200 is an accelerator by its own
// declaration. Requiring a render node of it would break every headless
// deployment whose driver exposes no DRM at all, which is a regression the
// render-node rule must not smuggle in.
func TestAnUnambiguousAcceleratorClassNeedsNoRenderNode(t *testing.T) {
	root := t.TempDir()
	writeDev(t, root, "0000:17:00.0", map[string]string{
		"class": "0x030200", "vendor": "0x10de", "device": "0x2330",
	}, nil, "nvidia")
	writeDev(t, root, "0000:18:00.0", map[string]string{
		"class": "0x120000", "vendor": "0x1e52", "device": "0xb140",
	}, nil, "")

	res := scan(root)
	if len(res.Devices) != 2 {
		t.Fatalf("got %d, want 2: 3D-controller and processing-accelerator classes are "+
			"unambiguous and must not depend on DRM", len(res.Devices))
	}
	if len(res.Ambiguous) != 0 {
		t.Errorf("Ambiguous = %v, want none", res.Ambiguous)
	}
}

// TestAbsentSysfsIsNotZeroDevices — unchanged behaviour, asserted because the
// return type moved from a slice to a struct and a nil-vs-empty slip here would
// turn "could not look" into "nothing there".
func TestAbsentSysfsIsNotZeroDevices(t *testing.T) {
	res := scan(filepath.Join(t.TempDir(), "does-not-exist"))
	if len(res.Devices) != 0 || len(res.Ambiguous) != 0 {
		t.Errorf("got %+v, want an empty result", res)
	}
}

// Class 0x0380 ("other display controller") takes the same path as 0x0300: it
// counts with a render node, and from a known vendor without one it makes the
// count unmeasurable rather than silently absent.
func TestOtherDisplayClassIsClassifiedLikeVGA(t *testing.T) {
	root := t.TempDir()
	writeDev(t, root, "0000:41:00.0", map[string]string{
		"class": "0x038000", "vendor": "0x1002", "device": "0x74a1",
	}, []string{"card1", "renderD129"}, "amdgpu")
	writeDev(t, root, "0000:42:00.0", map[string]string{
		"class": "0x038000", "vendor": "0x10de", "device": "0x2bb1",
	}, []string{"card2"}, "")
	writeDev(t, root, "0000:43:00.0", map[string]string{
		"class": "0x038000", "vendor": "0xbeef", "device": "0x0001",
	}, []string{"card3"}, "")

	res := scan(root)
	if len(res.Devices) != 1 || res.Devices[0].PCIAddress != "0000:41:00.0" {
		t.Errorf("Devices = %+v, want only the 0x0380 part with a render node", res.Devices)
	}
	if len(res.Ambiguous) != 1 || res.Ambiguous[0].PCIAddress != "0000:42:00.0" {
		t.Errorf("Ambiguous = %+v, want the known-vendor 0x0380 part with no render node", res.Ambiguous)
	}
}

// RDMA adapters are found by PCI class and vendor, not by driver: a ConnectX
// whose driver never bound still counts, and an ordinary NIC does not.
func TestHCAsAreFoundByClassAndVendorNotDriver(t *testing.T) {
	root := t.TempDir()
	writeDev(t, root, "0000:51:00.0", map[string]string{"class": "0x020700", "vendor": "0x15b3", "device": "0x1021"}, nil, "mlx5_core")
	writeDev(t, root, "0000:52:00.0", map[string]string{"class": "0x020000", "vendor": "0x15b3", "device": "0x1021"}, nil, "")    // RoCE mode, no driver
	writeDev(t, root, "0000:53:00.0", map[string]string{"class": "0x020700", "vendor": "0x1077", "device": "0x0001"}, nil, "")    // IB class, other vendor
	writeDev(t, root, "0000:54:00.0", map[string]string{"class": "0x020000", "vendor": "0x8086", "device": "0x1521"}, nil, "igb") // plain NIC
	writeDev(t, root, "0000:55:00.0", map[string]string{"class": "0x010802", "vendor": "0x15b3", "device": "0x0001"}, nil, "")    // not a NIC

	var got []string
	for _, d := range scanHCAs(root) {
		got = append(got, d.PCIAddress)
	}
	want := []string{"0000:51:00.0", "0000:52:00.0", "0000:53:00.0"}
	if len(got) != len(want) {
		t.Fatalf("HCAs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("HCAs = %v, want %v", got, want)
		}
	}
	if n := len(scanHCAs(t.TempDir())); n != 0 {
		t.Errorf("an empty sysfs yielded %d HCAs", n)
	}
}

// A catalogued part is counted by its vendor and device ID whatever class it
// presents as and whether or not a driver or render node exists — the case a
// class-only rule reports as unmeasurable.
func TestACataloguedIDCountsWithoutADriverOrRenderNode(t *testing.T) {
	root := t.TempDir()
	// RTX PRO 6000 class parts present as VGA; with nvidia-drm absent there is no render node.
	writeDev(t, root, "0000:61:00.0", map[string]string{"class": "0x030000", "vendor": "0x10de", "device": "0x2bb1"}, []string{"card0"}, "")
	// A class the rules do not know at all, but an ID that is catalogued.
	writeDev(t, root, "0000:62:00.0", map[string]string{"class": "0x068000", "vendor": "0x1002", "device": "0x74a1"}, nil, "")
	// Same vendor, uncatalogued device, VGA, no render node: still unmeasurable.
	writeDev(t, root, "0000:63:00.0", map[string]string{"class": "0x030000", "vendor": "0x10de", "device": "0xffff"}, []string{"card1"}, "")

	res := scan(root)
	if len(res.Devices) != 2 || res.Devices[0].PCIAddress != "0000:61:00.0" || res.Devices[1].PCIAddress != "0000:62:00.0" {
		t.Errorf("Devices = %+v, want the two catalogued parts", res.Devices)
	}
	if len(res.Ambiguous) != 1 || res.Ambiguous[0].PCIAddress != "0000:63:00.0" {
		t.Errorf("Ambiguous = %+v, want only the uncatalogued VGA part", res.Ambiguous)
	}
}

// The driver's own device list is read independently of the class rules.
func TestDriverBoundDevicesAreReadFromTheDriversOwnList(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{
		"bus/pci/drivers/nvidia/0000:01:00.0", "bus/pci/drivers/nvidia/0000:02:00.0",
		"bus/pci/drivers/nvidia/bind", "bus/pci/drivers/amdgpu/0000:03:00.0", "bus/pci/drivers/e1000e/0000:04:00.0",
	} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bound := driverBoundAddresses(root)
	if len(bound) != 3 {
		t.Fatalf("bound = %v, want the 3 nvidia/amdgpu bindings only", bound)
	}
	extra := uncountedDriverDevices(bound, []device{{PCIAddress: "0000:01:00.0"}, {PCIAddress: "0000:03:00.0"}})
	if len(extra) != 1 || extra[0] != "0000:02:00.0" {
		t.Errorf("uncounted = %v, want [0000:02:00.0]", extra)
	}
}
