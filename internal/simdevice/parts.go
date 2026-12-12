// Package simdevice simulates accelerator nodes for tests, so every supported
// part runs through the Go side of this project in CI, not only the parts
// someone has on hand (#771).
//
// A simulated node is a directory tree a probe reads exactly as it reads a
// real host: sysfs (PCI devices, amdgpu RAS counters, DRM render nodes,
// InfiniBand ports, network interfaces), procfs, /etc/os-release, a kernel
// log, and an `nvidia-smi` stand-in that answers `--query-gpu` from an
// NVML-shaped tree of one file per GPU per field. A node can also produce what
// a device runner would print on it (Stdout), so `burnin run` and the operator
// can be driven from plan to verdict for every part.
//
// Faults are injected per node: a lost device, an uncorrected ECC count, a
// thermally throttled board, a fabric link that drops during the observation
// window.
//
// WHAT THIS IS NOT. Nothing here runs a kernel. Device runners (the CUDA and
// HIP soak, smoke and bandwidth kernels) are out of scope, and so is a fake
// NVML shared library for the C++ host harnesses: device-runner stdout is
// SYNTHESISED in each runner's own vocabulary, which tests pin to the runner's
// source, to pkg/contract and to the real captures, but no number in it was
// measured. A simulated pass says the orchestration,
// plan resolution, thresholds, fold rules and envelope handle that part's
// shape; it says nothing about the part itself.
//
// Test support only: nothing outside a _test.go file may import it (a test
// enforces that). Beyond the standard library it uses only pkg/contract and
// pkg/runner, which carry no Kubernetes dependency, so a runner's tests can use
// it too.
package simdevice

import (
	"fmt"
	"strings"
)

// PCI vendor IDs.
const (
	VendorNVIDIA uint16 = 0x10de
	VendorAMD    uint16 = 0x1002
)

// Part is one accelerator part, and the node shape it is simulated in.
//
// VendorID, DeviceID and Arch are the values pkg/hwcatalog records for the
// same part (#766, #800); the simulator does not invent a part the catalog does
// not name. Model is the driver's name for it, which is not always the
// catalog's marketing name (nvidia-smi calls an H100 SXM5 "NVIDIA H100 80GB
// HBM3"). GPUs is the SIMULATED node's
// accelerator count: the catalog's reference platform where it states one
// (an HGX or UBB baseboard is eight, an NVL72 compute tray four, a DGX Spark
// one), and a stated configuration choice where it does not (a PCIe card has no
// reference platform, so it is simulated both as a one-card workstation and as
// an eight-card server).
type Part struct {
	// Name is the short identifier used in test names and directory names.
	Name string
	// Model is the name the driver reports (nvidia-smi's name column, the
	// device name a HIP runtime reports).
	Model    string
	VendorID uint16
	DeviceID uint16
	// Arch is the compiler target: sm_* for CUDA, gfx* for ROCm.
	Arch string
	// GPUs is how many accelerators the simulated node has.
	GPUs int
	// Class is the PCI class code the device presents. Data-centre NVIDIA
	// parts are 3D controllers (0x030200); GB10 and the RTX workstation cards
	// are VGA-class (0x030000) and are recognised by their DRM render node, as
	// measured on a GB10 (#380); AMD Instinct MI300-series parts are processing
	// accelerators (0x120000).
	Class string
	// ECC is false for a part whose memory has no ECC visible to NVML (GB10's
	// on-die-ECC LPDDR5X), which NVML answers [N/A] for.
	ECC bool
	// IBPorts is the number of InfiniBand HCAs on the node. Zero means the
	// node's fabric is one Ethernet interface.
	IBPorts int
}

// Vendor is the vendor's name in this project's vocabulary: the word hostinfo,
// fingerprint-probe and NodeFingerprint resolve the PCI vendor ID to.
func (p Part) Vendor() string {
	switch p.VendorID {
	case VendorNVIDIA:
		return "nvidia"
	case VendorAMD:
		return "amd"
	}
	return fmt.Sprintf("0x%04x", p.VendorID)
}

// ComputeCap is the CUDA compute capability ("9.0") for an sm_* target, and
// empty for anything else.
func (p Part) ComputeCap() string {
	sm, ok := strings.CutPrefix(p.Arch, "sm_")
	if !ok || len(sm) < 2 {
		return ""
	}
	return sm[:len(sm)-1] + "." + sm[len(sm)-1:]
}

// Parts is every simulated part. Every entry's PCI ID is one pkg/hwcatalog
// catalogues; a part not listed there is not simulated here.
var Parts = []Part{
	{Name: "rtx-pro-6000-ws", Model: "NVIDIA RTX PRO 6000 Blackwell Workstation Edition",
		VendorID: VendorNVIDIA, DeviceID: 0x2bb1, Arch: "sm_120", GPUs: 1, Class: "0x030000", ECC: true},
	{Name: "rtx-pro-6000-server", Model: "NVIDIA RTX PRO 6000 Blackwell Server Edition",
		VendorID: VendorNVIDIA, DeviceID: 0x2bb5, Arch: "sm_120", GPUs: 8, Class: "0x030200", ECC: true, IBPorts: 4},
	{Name: "h100-sxm", Model: "NVIDIA H100 80GB HBM3",
		VendorID: VendorNVIDIA, DeviceID: 0x2330, Arch: "sm_90", GPUs: 8, Class: "0x030200", ECC: true, IBPorts: 8},
	{Name: "h200-sxm", Model: "NVIDIA H200",
		VendorID: VendorNVIDIA, DeviceID: 0x2335, Arch: "sm_90", GPUs: 8, Class: "0x030200", ECC: true, IBPorts: 8},
	{Name: "b200", Model: "NVIDIA B200",
		VendorID: VendorNVIDIA, DeviceID: 0x2901, Arch: "sm_100", GPUs: 8, Class: "0x030200", ECC: true, IBPorts: 8},
	{Name: "b300", Model: "NVIDIA B300 SXM6 AC",
		VendorID: VendorNVIDIA, DeviceID: 0x3182, Arch: "sm_103", GPUs: 8, Class: "0x030200", ECC: true, IBPorts: 8},
	{Name: "gb200", Model: "NVIDIA GB200",
		VendorID: VendorNVIDIA, DeviceID: 0x2941, Arch: "sm_100", GPUs: 4, Class: "0x030200", ECC: true, IBPorts: 4},
	{Name: "gb300", Model: "NVIDIA GB300",
		VendorID: VendorNVIDIA, DeviceID: 0x31c2, Arch: "sm_103", GPUs: 4, Class: "0x030200", ECC: true, IBPorts: 4},
	{Name: "gb10", Model: "NVIDIA GB10",
		VendorID: VendorNVIDIA, DeviceID: 0x2e12, Arch: "sm_121", GPUs: 1, Class: "0x030000", ECC: false},
	{Name: "mi300x", Model: "AMD Instinct MI300X",
		VendorID: VendorAMD, DeviceID: 0x74a1, Arch: "gfx942", GPUs: 8, Class: "0x120000", ECC: true, IBPorts: 8},
	{Name: "mi325x", Model: "AMD Instinct MI325X",
		VendorID: VendorAMD, DeviceID: 0x74a5, Arch: "gfx942", GPUs: 8, Class: "0x120000", ECC: true, IBPorts: 8},
	{Name: "mi350x", Model: "AMD Instinct MI350X",
		VendorID: VendorAMD, DeviceID: 0x75a0, Arch: "gfx950", GPUs: 8, Class: "0x120000", ECC: true, IBPorts: 8},
	{Name: "mi355x", Model: "AMD Instinct MI355X",
		VendorID: VendorAMD, DeviceID: 0x75a3, Arch: "gfx950", GPUs: 8, Class: "0x120000", ECC: true, IBPorts: 8},
}

// PartNamed returns the part with the given Name.
func PartNamed(name string) (Part, bool) {
	for _, p := range Parts {
		if p.Name == name {
			return p, true
		}
	}
	return Part{}, false
}

// Labels are what a device plugin's labeller publishes on a Kubernetes node of
// this part, under the vendor's own domain: the product and the count. The
// operator's NodeFingerprint reads the vendor off that domain.
func (p Part) Labels() map[string]string {
	d := p.Vendor() + ".com/"
	return map[string]string{
		d + "gpu.product": strings.ReplaceAll(p.Model, " ", "-"),
		d + "gpu.count":   fmt.Sprint(p.GPUs),
	}
}

// Resource is the extended resource the vendor's device plugin advertises
// this part's accelerators as.
func (p Part) Resource() string { return p.Vendor() + ".com/gpu" }
