// Package hostinfo describes a machine that is not a cluster member.
//
// In a cluster, NodeFingerprint answers this: it reads labels a device plugin
// wrote and turns them into an inventory. At provisioning time none of that
// exists — no kubelet, no device plugin, no labels — and the machine still has
// to be described. A report needs the GPU model and driver version, test
// selection needs to know whether there is an accelerator at all, and a fabric
// test needs to know which interfaces are candidates.
//
// # Standard library only
//
// The same discipline every runner follows, for the same reason: this code runs
// on machines whose state is unknown, at the moment they are least trustworthy.
// A dependency that needs a package manager is a dependency that fails on the
// box you most need to inspect. TestNoThirdPartyImports keeps it that way.
//
// # PCI IDs are what the hardware says about itself
//
// The cluster path derives a vendor from the DNS domain of a label, which is
// elegant and depends entirely on something else having labelled the node. This
// reads /sys/bus/pci instead. A label can be absent, stale, or wrong; the vendor
// ID in a device's config space is what the card reports about itself.
//
// # Absent, never guessed
//
// A field this cannot establish is left at its zero value. An unrecognised PCI
// vendor is reported as its hex ID rather than as "unknown", because the ID is
// true and the word is not. That is the same rule pkg/report renders under, and
// the same rule the runners emit under.
package hostinfo

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Host is what could be established about a machine.
type Host struct {
	Hostname string
	// OSImage is the pretty name from /etc/os-release, e.g. "Ubuntu 24.04.1 LTS".
	OSImage string
	Kernel  string
	Arch    string
	CPUs    int
	// MemoryBytes is total physical memory, or zero when it could not be read.
	MemoryBytes int64

	// PrimaryIP is the address another machine would reach this host on, or
	// empty where none could be established.
	//
	// It is this package's answer to what a cluster calls a node's
	// `status.hostIP`, and it exists because a BurnInTest may ask for that
	// through the Downward API. In a cluster the kubelet fills it in; here
	// there is no kubelet, and a dispatcher that substituted an empty string
	// would hand a runner a variable that looks set and is not.
	//
	// EMPTY IS THE HONEST ANSWER for a host with no routable address, and the
	// caller must treat it as absence rather than as a value — the same rule
	// the rest of this package follows.
	PrimaryIP string

	Accelerators []Accelerator
	NICs         []NIC
}

// Accelerator is one PCI device that presents as a GPU or other accelerator.
type Accelerator struct {
	// PCIAddress is the slot, e.g. "0000:01:00.0" — what an engineer walking to
	// the rack needs.
	PCIAddress string
	// Vendor is the resolved name for a known ID: nvidia, amd, intel,
	// tenstorrent. For anything else it is the raw hex ID, because that is true
	// and "unknown" is not.
	Vendor string
	// VendorID and DeviceID are as reported by the device.
	VendorID string
	DeviceID string
	// Class is the PCI class code, kept so a caller can tell a 3D controller
	// from a processing accelerator without re-reading sysfs.
	Class string
	// Driver is the kernel module bound to the device, when one is.
	Driver string
}

// NIC is one network interface.
type NIC struct {
	Name string
	// SpeedMbps is zero when the link is down or the driver does not report it.
	SpeedMbps int32
	MTU       int32
	// LinkLayer is "ethernet" or "infiniband" when it could be determined.
	LinkLayer string
	// RDMADevice is the verbs device bound to this interface, when there is one.
	// Its presence is what makes an interface a fabric candidate.
	RDMADevice string
	// OperState is the kernel's own word: "up", "down", "unknown".
	OperState  string
	MACAddress string
}

// PCI vendor IDs for accelerators this project knows by name.
//
// A short list on purpose. It resolves the vendors this project has a NAME
// for (pkg/contract.AcceleratorVendors — that list, this table's values, and
// runners/fingerprint-probe's own copy are held to agreement by tests);
// everything else keeps its hex ID, which is more useful than a guess and
// cannot become wrong.
var pciVendors = map[string]string{
	"0x10de": "nvidia",
	"0x1002": "amd",
	"0x8086": "intel",
	"0x1e52": "tenstorrent",
	"0x1da3": "habana",
}

// acceleratorClasses are the PCI class prefixes that mean "accelerator"
// WITHOUT further questions being asked.
//
// 0x0302 is a 3D controller and 0x1200 is a processing accelerator. VGA
// (0x0300) is deliberately absent HERE, and is handled separately below: a
// display adapter is not what this operator measures, and on a node with an
// onboard VGA it would otherwise be reported as an accelerator the fleet does
// not have.
var acceleratorClasses = []string{"0x0302", "0x1200"}

// displayClass is the VGA-compatible-controller prefix.
//
// THIS IS NOT A SYNONYM FOR "NOT AN ACCELERATOR". A GB10 presents as
// 0x030000 — a fact that cost a fleet a false verdict before this package's
// sibling (runners/fingerprint-probe) special-cased it (#380): excluding VGA
// outright reported acceleratorCount=0 on a node compute-smoke measured at
// 104 TFLOPS in the same run, and a threshold on the count turned that into a
// FAIL, which is never retried. This package carried the fix later than its
// sibling did — nothing outside the sysfs read differs by vendor, so the
// discriminator below is the same one.
//
// The discriminator is not the class and not the vendor: it is whether the
// device exposes a DRM RENDER NODE. See hasRenderNode.
const displayClass = "0x0300"

// otherDisplayClass is 0x0380, "other display controller". Some parts present
// there instead of as 0x0300 or 0x0302, and a prefix list that stops at the two
// documented classes undercounts them. It takes exactly the VGA path: it counts
// with a render node, is unmeasurable from a known accelerator vendor without
// one, and is ignored otherwise.
const otherDisplayClass = "0x0380"

// isDisplay reports whether a PCI class is a display controller this scan has
// to classify further.
func isDisplay(class string) bool {
	c := strings.ToLower(class)
	return strings.HasPrefix(c, displayClass) || strings.HasPrefix(c, otherDisplayClass)
}

// knownAcceleratorIDs are PCI vendor:device pairs known to be compute
// accelerators, matched whatever class the device presents as and whether or not
// a DRM render node exists. They settle the one case class codes cannot: a
// catalogued part presenting as display class with no driver bound is counted
// rather than reported unmeasurable.
//
// A SMALL HAND-KEPT SUBSET, deliberately. It should fold into pkg/hwcatalog
// (which keys parts by the same vendor and device IDs) once that package
// lands; until then an ID missing here only means the class rules decide, as
// they did before. Every entry was checked on 2026-12-11 against the PCI ID
// Repository (https://pci-ids.ucw.cz/v2.2/pci.ids), whose names are noted
// below; 0x2e12 was also measured on a GB10. None but that one has been seen on
// hardware here.
var knownAcceleratorIDs = map[string]string{
	"0x10de:0x2e12": "NVIDIA GB10",                   // pci.ids: GB20B [GB10]
	"0x10de:0x2330": "NVIDIA H100 SXM",               // pci.ids: GH100 [H100 SXM5 80GB]
	"0x10de:0x2331": "NVIDIA H100 PCIe",              // pci.ids: GH100 [H100 PCIe]
	"0x10de:0x2335": "NVIDIA H200 SXM",               // pci.ids: GH100 [H200 SXM 141GB]
	"0x10de:0x2901": "NVIDIA B200",                   // pci.ids: GB100 [B200]
	"0x10de:0x2bb1": "NVIDIA RTX PRO 6000 Blackwell", // pci.ids: GB202GL [RTX PRO 6000 Blackwell Workstation Edition]
	"0x1002:0x74a1": "AMD Instinct MI300X",           // pci.ids: Aqua Vanjaram [Instinct MI300X]
	"0x1002:0x74a5": "AMD Instinct MI325X",           // pci.ids: Aqua Vanjaram [Instinct MI325X]
	"0x1002:0x75a3": "AMD Instinct MI355X",           // pci.ids: Aqua Vanjaram [Instinct MI355X]
	"0x1002:0x1586": "AMD Strix Halo (gfx1151)",      // pci.ids: Strix Halo [Radeon Graphics ...]
}

func knownAcceleratorDevice(vendorID, deviceID string) bool {
	_, ok := knownAcceleratorIDs[strings.ToLower(vendorID)+":"+strings.ToLower(deviceID)]
	return ok
}

// hasRenderNode reports whether a PCI device exposes a DRM render node.
//
// This is the question "can this thing COMPUTE?", asked of the kernel rather
// than inferred from a class code or a vendor table.
//
// A DRM driver only gets a renderD* node when it declares DRIVER_RENDER. A
// display-only controller — the ASPEED or Matrox VGA on a server baseboard —
// exposes drm/card* and no render node, which is exactly the false positive
// the old VGA exclusion was protecting against. An accelerator exposes both.
//
// Measured on a GB10 (2026-08-17): 000f:01:00.0, class 0x030000, driver nvidia,
// drm/ containing card0 AND renderD128 — and it was the only PCI device on the
// node with a drm/ directory at all.
//
// Deliberately NOT a vendor allowlist and NOT a driver allowlist. Both work on
// today's evidence and both are lists somebody has to maintain, which is the
// shape this project keeps out of the reconciler: adding support for a vendor
// should mean adding a runner, not adding a name to a table here.
func hasRenderNode(deviceDir string) bool {
	entries, err := os.ReadDir(filepath.Join(deviceDir, "drm"))
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "renderD") {
			return true
		}
	}
	return false
}

// knownAcceleratorVendor reports whether this project has a NAME for the
// vendor. Used ONLY to decide whether an unclassifiable display device is
// worth reporting as ambiguous rather than silently dropped — never to
// decide that something IS an accelerator. See runners/fingerprint-probe's
// copy of this function, which the same reasoning applies to.
func knownAcceleratorVendor(vendorID string) bool {
	_, ok := pciVendors[strings.ToLower(vendorID)]
	return ok
}

// Options controls where the probe reads from. The zero value reads the real
// host; tests supply a fixture root.
type Options struct {
	// SysfsRoot defaults to /sys.
	SysfsRoot string
	// EtcRoot defaults to /etc.
	EtcRoot string
	// ProcRoot defaults to /proc.
	ProcRoot string
}

func (o Options) sysfs() string {
	if o.SysfsRoot != "" {
		return o.SysfsRoot
	}
	return "/sys"
}

func (o Options) etc() string {
	if o.EtcRoot != "" {
		return o.EtcRoot
	}
	return "/etc"
}

func (o Options) proc() string {
	if o.ProcRoot != "" {
		return o.ProcRoot
	}
	return "/proc"
}

// Probe describes the host.
//
// It never returns an error. Every part is independent and optional: a machine
// with no accelerators, no RDMA, and no /etc/os-release is a legitimate thing to
// describe, and the answer is a Host with fewer fields set rather than a
// failure. A caller that needs a particular field checks for it.
func Probe(opts Options) Host {
	h := Host{
		Arch: runtime.GOARCH,
		CPUs: runtime.NumCPU(),
	}
	if name, err := os.Hostname(); err == nil {
		h.Hostname = name
	}
	h.OSImage = osPrettyName(opts.etc())
	h.Kernel = kernelRelease(opts.proc())
	h.MemoryBytes = totalMemory(opts.proc())
	h.Accelerators = accelerators(opts.sysfs())
	h.NICs = nics(opts.sysfs())
	h.PrimaryIP = PrimaryIP()
	return h
}

// PrimaryIP is the address another machine would reach this host on, or empty.
//
// # Why the routing table and not the interface list
//
// A burn-in box has several addresses — a management NIC, one or more fabric
// NICs, docker0, a loopback — and "the host's IP" is only well defined as a
// question about ROUTING: which of them would a packet to another machine leave
// from. Picking the first non-loopback address off the interface list answers a
// different question, and on a two-NIC machine it answers it wrong about half
// the time. A wrong address here is worse than none, because a runner handed
// one has no way to tell it apart from a right one.
//
// So the routing table is asked directly. A UDP "connection" SENDS NOTHING:
// connect(2) on a datagram socket only fixes the peer and makes the kernel
// choose a route and therefore a source address, which is exactly the question.
// The destination is a TEST-NET-1 address (RFC 5737) that exists to be
// unroutable-in-practice and is never contacted; any address served by the
// default route would do, and this one cannot be mistaken for a real service.
//
// This is also what a kubelet does to fill status.hostIP when it is not told
// one, so the two dispatchers answer the same question the same way.
//
// The fallback is the interface list, for a host with no default route at all —
// a lab machine on an isolated fabric, which is a real burn-in configuration.
// There the heuristic is all there is, and it is better than nothing because a
// host with exactly one global address has no ambiguity to get wrong.
func PrimaryIP() string {
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		defer func() { _ = c.Close() }()
		if a, ok := c.LocalAddr().(*net.UDPAddr); ok && a.IP != nil && !a.IP.IsUnspecified() {
			return a.IP.String()
		}
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	// IPv4 first, then IPv6. Both are global unicast — loopback, multicast,
	// link-local and unspecified are already excluded below — so a single pass
	// would return whichever the interface ordering happened to put first, and
	// hand a v6 address to a fleet whose peers are addressed in v4. A kubelet's
	// status.hostIP is v4 on every cluster this runs against.
	for _, want4 := range []bool{true, false} {
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP == nil || !n.IP.IsGlobalUnicast() {
				continue
			}
			if is4 := n.IP.To4() != nil; is4 != want4 {
				continue
			}
			return n.IP.String()
		}
	}
	return ""
}

// osPrettyName reads PRETTY_NAME from os-release.
//
// The value is quoted in the file and the quotes are not part of it.
func osPrettyName(etcRoot string) string {
	f, err := os.Open(filepath.Join(etcRoot, "os-release"))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	s := bufio.NewScanner(f)
	for s.Scan() {
		key, value, ok := strings.Cut(s.Text(), "=")
		if ok && key == "PRETTY_NAME" {
			return strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	return ""
}

// kernelRelease reads the version from /proc/sys/kernel/osrelease.
//
// Read rather than shelled out to `uname`: the file is the same source uname
// uses, and reading it needs no subprocess on a box that may be short of them.
func kernelRelease(procRoot string) string {
	b, err := os.ReadFile(filepath.Join(procRoot, "sys", "kernel", "osrelease"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// totalMemory reads MemTotal from /proc/meminfo, in bytes.
func totalMemory(procRoot string) int64 {
	f, err := os.Open(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()

	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		// "MemTotal:  131923412 kB"
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0
			}
			return kb * 1024
		}
	}
	return 0
}

// accelerators walks /sys/bus/pci/devices.
func accelerators(sysfsRoot string) []Accelerator {
	entries, err := os.ReadDir(filepath.Join(sysfsRoot, "bus", "pci", "devices"))
	if err != nil {
		return nil
	}

	roles := amdDisplayGPURoles(sysfsRoot, entries)
	var out []Accelerator
	for _, e := range entries {
		dir := filepath.Join(sysfsRoot, "bus", "pci", "devices", e.Name())
		class := readTrimmed(filepath.Join(dir, "class"))
		vendorID := readTrimmed(filepath.Join(dir, "vendor"))
		role, ruled := roles[e.Name()]

		switch {
		case isAccelerator(class) || knownAcceleratorDevice(vendorID, readTrimmed(filepath.Join(dir, "device"))):
			// An unambiguous accelerator class. No further question.
		case ruled:
			// An AMD display GPU with no RAS block: the integrated GPU on the
			// CPU package beside NVIDIA GPUs (not an accelerator), or an APU
			// such as gfx1151 on a node with none (the accelerator). The rule
			// is the one the runners carry in zz_runnerlib.go; undetermined is
			// dropped, as the ambiguous case below is.
			if role != DisplayGPUAccelerator {
				continue
			}
		case isDisplay(class) && hasRenderNode(dir):
			// Display class WITH a render node: it computes, so it counts —
			// the GB10 case (#380).
		case isDisplay(class) && knownAcceleratorVendor(vendorID):
			// Display class, no render node, from a vendor that makes
			// accelerators. Unclassifiable from sysfs alone — could be a
			// display adapter, could be an accelerator whose driver never
			// bound. This package has no "ambiguous" list to put it in (its
			// one caller wants a flat descriptor, not an unmeasurable count);
			// dropping it is the same answer runners/fingerprint-probe gives
			// for acceleratorCount either way — neither certifies a guess.
			continue
		default:
			continue
		}
		a := Accelerator{
			PCIAddress: e.Name(),
			VendorID:   vendorID,
			DeviceID:   readTrimmed(filepath.Join(dir, "device")),
			Class:      class,
			Driver:     driverOf(dir),
		}
		if name, ok := pciVendors[strings.ToLower(vendorID)]; ok {
			a.Vendor = name
		} else {
			// The hex ID is true; "unknown" is not.
			a.Vendor = vendorID
		}
		out = append(out, a)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].PCIAddress < out[j].PCIAddress })
	return out
}

// isAccelerator matches a PCI class against the accelerator prefixes.
//
// The class file is "0x030200" — class, subclass, then programming interface —
// so the comparison is on the first six characters' worth of prefix.
func isAccelerator(class string) bool {
	c := strings.ToLower(class)
	for _, want := range acceleratorClasses {
		if strings.HasPrefix(c, want) {
			return true
		}
	}
	return false
}

// driverOf resolves the bound kernel module from the driver symlink.
func driverOf(deviceDir string) string {
	target, err := os.Readlink(filepath.Join(deviceDir, "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// nics walks /sys/class/net.
//
// Loopback is skipped: it is never a burn-in candidate and listing it invites a
// caller to treat interface count as meaningful.
func nics(sysfsRoot string) []NIC {
	entries, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "net"))
	if err != nil {
		return nil
	}

	rdma := rdmaDevices(sysfsRoot)

	var out []NIC
	for _, e := range entries {
		name := e.Name()
		if name == "lo" {
			continue
		}
		dir := filepath.Join(sysfsRoot, "class", "net", name)

		n := NIC{
			Name:       name,
			OperState:  readTrimmed(filepath.Join(dir, "operstate")),
			MACAddress: readTrimmed(filepath.Join(dir, "address")),
			LinkLayer:  linkLayer(readTrimmed(filepath.Join(dir, "type"))),
			RDMADevice: rdma[name],
		}
		// speed and mtu are absent or unreadable on a down link, which is a
		// fact about the link rather than an error.
		n.SpeedMbps = int32(readInt(filepath.Join(dir, "speed")))
		n.MTU = int32(readInt(filepath.Join(dir, "mtu")))
		out = append(out, n)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// linkLayer maps the ARPHRD type in /sys/class/net/*/type.
//
// 1 is Ethernet and 32 is InfiniBand. Anything else is left empty rather than
// guessed — a wrong link layer would send a fabric test at the wrong interface.
func linkLayer(t string) string {
	switch strings.TrimSpace(t) {
	case "1":
		return "ethernet"
	case "32":
		return "infiniband"
	default:
		return ""
	}
}

// rdmaDevices maps a network interface name to the verbs device bound to it.
//
// The presence of one is what makes an interface a fabric candidate — it is the
// difference between an interface a burn-in can measure with RDMA and one it
// cannot. The mapping lives under each verbs device's own directory, so this
// walks those rather than guessing a name from the interface.
func rdmaDevices(sysfsRoot string) map[string]string {
	out := map[string]string{}
	devices, err := os.ReadDir(filepath.Join(sysfsRoot, "class", "infiniband"))
	if err != nil {
		return out
	}
	for _, d := range devices {
		// .../infiniband/<verbs>/device/net/<ifname>
		netDir := filepath.Join(sysfsRoot, "class", "infiniband", d.Name(), "device", "net")
		ifaces, err := os.ReadDir(netDir)
		if err != nil {
			continue
		}
		for _, iface := range ifaces {
			out[iface.Name()] = d.Name()
		}
	}
	return out
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// readInt returns 0 for an unreadable or non-numeric file.
//
// A down link's speed file returns -1 or EINVAL depending on the driver, and
// neither is a speed. Zero means "not established", consistently.
func readInt(path string) int64 {
	v, err := strconv.ParseInt(readTrimmed(path), 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// The AMD display-GPU rule, a copy of the one hack/runnerlib/runnerlib.go.src
// stamps into fingerprint-probe and host-health (this package cannot import a
// runner, nor a runner this package). runners/fingerprint-probe's conformance
// test holds the two scans to the same answer, iGPU and APU cases included.
// pkg/nodetelemetry reads it through AMDDisplayGPURoles rather than keeping a
// third copy, so the node sampler and this scan cannot disagree (#1133).

// DisplayGPURole is what the AMD display-GPU rule says about one PCI function
// of its shape: an amdgpu-bound display-class (0x0300, 0x0380) function with
// no ras/ directory.
type DisplayGPURole int

const (
	// DisplayGPUAccelerator: an APU on a node positively without NVIDIA
	// hardware. It is the node's accelerator and is counted.
	DisplayGPUAccelerator DisplayGPURole = iota
	// DisplayGPUBesideNVIDIA: the CPU package's integrated GPU on a node with
	// an NVIDIA GPU on the bus. Not an accelerator; never counted or sampled.
	DisplayGPUBesideNVIDIA
	// DisplayGPUUndetermined: NVIDIA was neither seen nor ruled out, so
	// whether the function is an accelerator cannot be established.
	DisplayGPUUndetermined
)

// String names the role for a reason or a log line.
func (r DisplayGPURole) String() string {
	switch r {
	case DisplayGPUAccelerator:
		return "AMD display GPU without RAS on a node without NVIDIA: the accelerator"
	case DisplayGPUBesideNVIDIA:
		return "AMD display GPU without RAS beside an NVIDIA GPU: the CPU's integrated GPU, not an accelerator"
	default:
		return "AMD display GPU without RAS, NVIDIA neither seen nor ruled out: not established as an accelerator"
	}
}

// AMDDisplayGPURoles applies the AMD display-GPU rule to every PCI function
// under sysfsRoot (/sys when empty), keyed by PCI address. A function absent
// from the map is outside the rule: not of its shape, or an accelerator by
// class (0x0302, 0x1200) or catalogued device ID, which the rule never
// overrides. It is the same decision Probe's accelerator list makes.
func AMDDisplayGPURoles(sysfsRoot string) map[string]DisplayGPURole {
	if sysfsRoot == "" {
		sysfsRoot = "/sys"
	}
	entries, err := os.ReadDir(filepath.Join(sysfsRoot, "bus", "pci", "devices"))
	if err != nil {
		return map[string]DisplayGPURole{}
	}
	return amdDisplayGPURoles(sysfsRoot, entries)
}

func amdDisplayGPURoles(sysfsRoot string, entries []os.DirEntry) map[string]DisplayGPURole {
	base := filepath.Join(sysfsRoot, "bus", "pci", "devices")
	out := map[string]DisplayGPURole{}
	var nvidiaOnBus, nvidiaAbsent, evidenceRead bool
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		class := readTrimmed(filepath.Join(dir, "class"))
		if isAccelerator(class) || knownAcceleratorDevice(readTrimmed(filepath.Join(dir, "vendor")), readTrimmed(filepath.Join(dir, "device"))) {
			continue
		}
		if !isDisplay(class) || !amdDisplayGPUShape(class, driverOf(dir), hasRAS(dir)) {
			continue
		}
		if !evidenceRead {
			nvidiaOnBus, nvidiaAbsent = nvidiaEvidence(sysfsRoot, base, entries)
			evidenceRead = true
		}
		out[e.Name()] = amdDisplayGPURoleOn(nvidiaOnBus, nvidiaAbsent)
	}
	return out
}

// amdDisplayGPUShape: an amdgpu-bound display-class (0x0300, 0x0380) function
// with no ras/ directory.
func amdDisplayGPUShape(class, driver string, hasRAS bool) bool {
	c := strings.ToLower(strings.TrimSpace(class))
	return driver == "amdgpu" && !hasRAS && (strings.HasPrefix(c, "0x0300") || strings.HasPrefix(c, "0x0380"))
}

// amdDisplayGPURoleOn: beside an NVIDIA GPU it is not an accelerator; on a
// node positively without NVIDIA hardware it is; otherwise undetermined.
func amdDisplayGPURoleOn(nvidiaGPUOnBus, nvidiaAbsent bool) DisplayGPURole {
	switch {
	case nvidiaGPUOnBus:
		return DisplayGPUBesideNVIDIA
	case nvidiaAbsent:
		return DisplayGPUAccelerator
	default:
		return DisplayGPUUndetermined
	}
}

// hasRAS reports whether an amdgpu device exposes the driver's ras/ directory.
func hasRAS(deviceDir string) bool {
	info, err := os.Stat(filepath.Join(deviceDir, "ras"))
	return err == nil && info.IsDir()
}

// nvidiaEvidence mirrors runners/fingerprint-probe's: onBus is an NVIDIA
// function of class 0x0300 or 0x0302 on the bus; absent is every vendor file
// read with none NVIDIA's and neither the nvidia nor the nvgpu module loaded.
func nvidiaEvidence(sysfsRoot, base string, entries []os.DirEntry) (onBus, absent bool) {
	absent = len(entries) > 0
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		vendor := strings.ToLower(readTrimmed(filepath.Join(dir, "vendor")))
		if vendor == "" {
			absent = false
			continue
		}
		if vendor != "0x10de" {
			continue
		}
		absent = false
		class := strings.ToLower(readTrimmed(filepath.Join(dir, "class")))
		if strings.HasPrefix(class, "0x0300") || strings.HasPrefix(class, "0x0302") {
			onBus = true
		}
	}
	modules, err := os.ReadDir(filepath.Join(sysfsRoot, "module"))
	if err != nil || len(modules) == 0 {
		return onBus, false
	}
	for _, m := range modules {
		if m.Name() == "nvidia" || m.Name() == "nvgpu" {
			return onBus, false
		}
	}
	return onBus, absent
}
