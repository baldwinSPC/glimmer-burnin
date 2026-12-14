// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// testdata/firmware/{healthy,mixed} hold sys/ and proc/ trees. healthy: two
// NVIDIA GPUs on one VBIOS, a BMC, a BIOS, two RDMA NICs (one of them also an
// Ethernet interface, RoCE), two plain Ethernet NICs and two NVMe drives on
// one firmware each. mixed: the GPUs and the drives disagree, an AMD GPU is
// added, one RDMA NIC has no fw_ver, and there is no BIOS version and no BMC.
// testdata/firmware/nvidia-smi.xml stands in for `nvidia-smi -q -x`.

// sameFirmware is the ethtool ioctl on a host where every NIC answers.
func sameFirmware(ifname string) (string, string, error) { return "igb", "3.25.0", nil }

// noHostNetwork is the ioctl from a pod in its own network namespace.
func noHostNetwork(string) (string, string, error) { return "", "", errors.New("no such device") }

func smiFixture(t *testing.T) func() ([]byte, error) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "firmware", "nvidia-smi.xml"))
	if err != nil {
		t.Fatal(err)
	}
	return func() ([]byte, error) { return b, nil }
}

var nvidiaPair = []device{
	{PCIAddress: "0000:3b:00.0", VendorID: "0x10de", DeviceID: "0x2330", Vendor: "nvidia"},
	{PCIAddress: "0000:5e:00.0", VendorID: "0x10de", DeviceID: "0x2330", Vendor: "nvidia"},
}

func firmware(t *testing.T, tree string, devices []device, src firmwareSources) map[string]string {
	t.Helper()
	root := filepath.Join("testdata", "firmware", tree)
	got := map[string]string{}
	for _, m := range readFirmware(filepath.Join(root, "sys"), filepath.Join(root, "proc"), devices, src) {
		if _, dup := got[m.key]; dup {
			t.Errorf("%s emitted twice", m.key)
		}
		got[m.key] = m.val
	}
	return got
}

func TestFirmwareOfAHealthyNode(t *testing.T) {
	got := firmware(t, "healthy", nvidiaPair, firmwareSources{drvinfo: sameFirmware})
	expect(t, got, map[string]string{
		"biosVersion": "2.3.4", "biosVendor": "Example Firmware", "biosDate": "03/14/2026",
		"systemVendor": "Example Systems", "systemProductName": "EX-8000", "boardName": "EXB-1",
		"bmcFirmwareVersion": "7.10 aux 0x00 0x00 0x00 0x0b",
		"gpuVbiosVersions":   "96.00.89.00.01",
		"gpuVbiosMixed":      "0",
		// The RoCE port is counted once, from sysfs; the two onboard ports
		// come from the ioctl.
		"nicFirmwareVersions":   "28.39.1002,3.25.0",
		"nicFirmwareMixed":      "0",
		"nvmeFirmwareRevisions": "nvme0=GDC7102Q,nvme1=GDC7102Q",
		"nvmeFirmwareMixed":     "0",
		// No nvidia-smi: InfoROM is NVML-only, so it is unknown.
		"gpuInforomVersions": "n/a", "gpuInforomMixed": "n/a",
	})
	// The serial is digested, never emitted; the placeholder board serial is
	// not digested at all, or every unprogrammed board would share one digest.
	if d := got["systemSerialDigest"]; len(d) != 16 || strings.Contains(d, "SN-0001") {
		t.Errorf("systemSerialDigest = %q, want a 16-hex digest", d)
	}
	if d, ok := got["boardSerialDigest"]; ok {
		t.Errorf("boardSerialDigest = %q emitted for a placeholder serial", d)
	}
	for k, v := range got {
		if strings.Contains(v, "SN-0001") {
			t.Errorf("%s carries the raw serial: %q", k, v)
		}
	}
}

func TestFirmwareMixedAndUnreadable(t *testing.T) {
	amd := device{PCIAddress: "0000:86:00.0", VendorID: "0x1002", DeviceID: "0x74a1", Vendor: "amd"}
	got := firmware(t, "mixed", append(append([]device{}, nvidiaPair...), amd), firmwareSources{drvinfo: sameFirmware})
	expect(t, got, map[string]string{
		// Unreadable is n/a, never omitted and never a guess.
		"biosVersion":        "n/a",
		"bmcFirmwareVersion": "n/a",
		// Two NVIDIA cards of one model on two VBIOSes; the AMD card is its
		// own model, so it does not count as a mix.
		"gpuVbiosVersions": "113-D67301-063,96.00.74.00.0B,96.00.89.00.01",
		"gpuVbiosMixed":    "1",
		// mlx5_1 has no fw_ver: the list cannot certify the NIC that did not
		// answer, so both figures are n/a.
		"nicFirmwareVersions":   "n/a",
		"nicFirmwareMixed":      "n/a",
		"nvmeFirmwareRevisions": "nvme0=GDC7102Q,nvme1=GDC7202Q",
		"nvmeFirmwareMixed":     "1",
	})
	if d := got["gpuSerialDigests"]; len(d) != 16 {
		t.Errorf("gpuSerialDigests = %q, want one 16-hex digest for the AMD card", d)
	}
}

func TestFirmwareOnAnEmptyTreeIsUnmeasurable(t *testing.T) {
	root := t.TempDir()
	got := map[string]string{}
	for _, m := range readFirmware(root, root, nil, firmwareSources{drvinfo: sameFirmware}) {
		got[m.key] = m.val
	}
	expect(t, got, map[string]string{
		"biosVersion": "n/a", "bmcFirmwareVersion": "n/a",
		"gpuVbiosVersions": "n/a", "nicFirmwareVersions": "n/a", "nvmeFirmwareRevisions": "n/a",
		"gpuInforomVersions": "n/a", "gpuInforomMixed": "n/a",
		"nicFirmwareMixed": "n/a", "nvmeFirmwareMixed": "n/a",
		// No accelerator: nothing can disagree, which is a true zero.
		"gpuVbiosMixed": "0",
	})
	for _, k := range []string{"biosVendor", "systemSerialDigest", "gpuSerialDigests"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s = %q emitted with nothing to read", k, v)
		}
	}
}

// Every name this file emits is registered, and every version list survives
// the parser into a manifest comparison: the runner's output, parsed as a
// dispatcher parses it, run through pkg/verdict exactly as a verdict would be.
func TestFirmwareThroughTheManifest(t *testing.T) {
	var lines []string
	for _, m := range readFirmware(filepath.Join("testdata", "firmware", "mixed", "sys"),
		filepath.Join("testdata", "firmware", "mixed", "proc"), nvidiaPair, firmwareSources{drvinfo: sameFirmware, nvidiaSMI: smiFixture(t)}) {
		if _, ok := contract.Lookup(m.key); !ok {
			t.Errorf("%s is emitted but not registered in pkg/contract", m.key)
		}
		lines = append(lines, m.key+"="+sanitize(m.val))
	}
	res := runner.Parse("fingerprint-probe", strings.Join(lines, "\n"), 0)

	man, err := verdict.ParseManifest([]byte(`{"components": [
		{"metric": "gpuInforomVersions", "allowed": ["G520.0200.00.05"]},
		{"metric": "nvmeFirmwareRevisions", "allowed": ["GDC7102Q", "GDC7202Q"]},
		{"metric": "biosVersion", "allowed": ["2.3.4"]},
		{"metric": "kernelRelease", "allowed": ["6.14.0-1007-nvidia"]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	metrics, unmeasurable, err := verdict.ApplyManifest(man, res.Metrics, res.Unmeasurable)
	if err != nil {
		t.Fatal(err)
	}
	if got := metrics["gpuInforomVersionsConformant"]; got != "0" {
		t.Errorf("gpuInforomVersionsConformant = %q, want 0 (G520.0200.00.04 is not allowed)", got)
	}
	if got := metrics["kernelReleaseConformant"]; got != "1" {
		t.Errorf("kernelReleaseConformant = %q, want 1", got)
	}
	if got := metrics["nvmeFirmwareRevisionsConformant"]; got != "1" {
		t.Errorf("nvmeFirmwareRevisionsConformant = %q, want 1", got)
	}
	if !unmeasurable["biosVersionConformant"] || !unmeasurable["manifestNonConformant"] {
		t.Errorf("an unreadable BIOS must make its conformance and the node-wide count unmeasurable; got %v", unmeasurable)
	}
	out := verdict.Evaluate(metrics, unmeasurable, []contract.Threshold{
		{Metric: "gpuInforomVersionsConformant", Comparison: contract.EQ, Value: "1"},
	})
	if out.Passed {
		t.Error("a GPU off the manifest passed its conformance gate")
	}
}

func TestNvidiaSMISuppliesInforomSerialAndPartNumber(t *testing.T) {
	got := firmware(t, "healthy", nvidiaPair, firmwareSources{drvinfo: sameFirmware, nvidiaSMI: smiFixture(t)})
	expect(t, got, map[string]string{
		"gpuVbiosVersions":    "96.00.89.00.01",
		"gpuVbiosMixed":       "0",
		"gpuInforomVersions":  "G520.0200.00.04,G520.0200.00.05",
		"gpuInforomMixed":     "1",
		"gpuBoardPartNumbers": "692-2G520-0200-000",
		"driverVersion":       "570.124.06",
		"cudaVersion":         "12.8",
	})
	if d := strings.Split(got["gpuSerialDigests"], ","); len(d) != 2 || len(d[0]) != 16 {
		t.Errorf("gpuSerialDigests = %q, want two 16-hex digests", got["gpuSerialDigests"])
	}
	for k, v := range got {
		if strings.Contains(v, "1650000000001") {
			t.Errorf("%s carries a raw GPU serial: %q", k, v)
		}
	}

	// nvidia-smi that fails leaves the procfs VBIOS and makes InfoROM n/a.
	got = firmware(t, "healthy", nvidiaPair, firmwareSources{drvinfo: sameFirmware,
		nvidiaSMI: func() ([]byte, error) { return nil, errors.New("exit 9") }})
	expect(t, got, map[string]string{"gpuVbiosVersions": "96.00.89.00.01", "gpuInforomVersions": "n/a"})
}

func TestEthernetFirmwareNeedsTheIoctl(t *testing.T) {
	// From a pod without hostNetwork the onboard ports cannot be asked: the
	// RDMA NICs alone must not certify the node's NICs.
	got := firmware(t, "healthy", nil, firmwareSources{drvinfo: noHostNetwork})
	expect(t, got, map[string]string{"nicFirmwareVersions": "n/a", "nicFirmwareMixed": "n/a"})

	// Two ports of one model on two firmware versions.
	got = firmware(t, "healthy", nil, firmwareSources{drvinfo: func(ifname string) (string, string, error) {
		if ifname == "eno2" {
			return "igb", "3.30.0", nil
		}
		return "igb", "3.25.0", nil
	}})
	expect(t, got, map[string]string{"nicFirmwareVersions": "28.39.1002,3.25.0,3.30.0", "nicFirmwareMixed": "1"})
}

func TestBIOSSettingsOfRecord(t *testing.T) {
	got := firmware(t, "healthy", nil, firmwareSources{drvinfo: sameFirmware})
	expect(t, got, map[string]string{
		"uefiBoot": "1", "secureBootEnabled": "1", "secureBootSetupMode": "0", "iommuEnabled": "1",
	})
	if !strings.Contains(got["biosSettingsNotReadable"], "vendor") {
		t.Errorf("biosSettingsNotReadable = %q, want the reason", got["biosSettingsNotReadable"])
	}

	// A legacy boot: /sys/firmware is there and efi is not. SecureBoot is
	// then not a setting this machine has, and there is no IOMMU class.
	got = firmware(t, "mixed", nil, firmwareSources{drvinfo: sameFirmware})
	expect(t, got, map[string]string{
		"uefiBoot": "0", "secureBootEnabled": "n/a", "secureBootSetupMode": "n/a", "iommuEnabled": "n/a",
	})

	// An IOMMU class with nothing registered is a firmware that left it off.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "class", "iommu"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range biosSettings(root) {
		out[m.key] = m.val
	}
	expect(t, out, map[string]string{"iommuEnabled": "0", "uefiBoot": "n/a"})
}

func TestGPUUUIDsAreDigested(t *testing.T) {
	got := firmware(t, "healthy", nvidiaPair, firmwareSources{drvinfo: sameFirmware, nvidiaSMI: smiFixture(t)})
	d := strings.Split(got["gpuUuidDigests"], ",")
	if len(d) != 2 || len(d[0]) != 16 || d[0] == d[1] {
		t.Fatalf("gpuUuidDigests = %q, want two distinct 16-hex digests", got["gpuUuidDigests"])
	}
	for k, v := range got {
		if strings.Contains(v, "GPU-0000") {
			t.Errorf("%s carries a raw UUID: %q", k, v)
		}
	}
	amd := device{PCIAddress: "0000:86:00.0", VendorID: "0x1002", DeviceID: "0x74a1", Vendor: "amd"}
	got = firmware(t, "mixed", []device{amd}, firmwareSources{drvinfo: sameFirmware})
	if len(got["gpuUuidDigests"]) != 16 {
		t.Errorf("AMD unique_id digest = %q", got["gpuUuidDigests"])
	}
}

// #955: the kernel, amdgpu and ROCm versions. The kernel is every node's; the
// amdgpu and ROCm figures appear only where AMD hardware or its driver is,
// and ROCm only from a mount the profile names, never the image's own.
func TestKernelAmdgpuAndROCmVersions(t *testing.T) {
	got := firmware(t, "healthy", nvidiaPair, firmwareSources{drvinfo: sameFirmware})
	expect(t, got, map[string]string{"kernelRelease": "6.8.0-60-generic"})
	for _, k := range []string{"amdgpuDriverVersion", "rocmVersion"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s = %q on an NVIDIA node", k, v)
		}
	}

	amd := device{PCIAddress: "0000:86:00.0", VendorID: "0x1002", DeviceID: "0x74a1", Vendor: "amd"}
	rocm := filepath.Join("testdata", "firmware", "rocm")
	got = firmware(t, "mixed", []device{amd}, firmwareSources{drvinfo: sameFirmware, rocmRoot: rocm})
	expect(t, got, map[string]string{
		"kernelRelease": "6.14.0-1007-nvidia", "amdgpuDriverVersion": "6.12.12", "rocmVersion": "6.4.0-15158",
	})

	// No ROCm mount: n/a, not the image's ROCm and not omitted.
	got = firmware(t, "mixed", []device{amd}, firmwareSources{drvinfo: sameFirmware})
	expect(t, got, map[string]string{"rocmVersion": "n/a"})

	// The in-tree amdgpu has no module version: n/a, as amd-smi says N/A.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "module", "amdgpu"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range softwareVersions(root, root, "", nil) {
		out[m.key] = m.val
	}
	expect(t, out, map[string]string{"kernelRelease": "n/a", "amdgpuDriverVersion": "n/a", "rocmVersion": "n/a"})
}
