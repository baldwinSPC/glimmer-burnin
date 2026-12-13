package simdevice

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Fault is a failure injected into a simulated node.
type Fault string

const (
	// LostDevice is an accelerator that has fallen off the bus: GPU 1 (GPU 0
	// on a one-GPU node). sysfs still lists it — its IDs and class are the
	// kernel's cached enumeration — but nothing behind it answers: NVML cannot
	// get a handle to it, amdgpu exposes no RAS counters for it, and a device
	// runner sees one device fewer than the bus lists.
	LostDevice Fault = "lost-device"
	// ECCUncorrected is a lifetime uncorrected ECC count of 2 on GPU 0: NVML's
	// aggregate counter on NVIDIA, the UMC block's "ue" in amdgpu's RAS sysfs
	// on AMD. A part with no ECC subsystem (GB10, Strix Halo) has nowhere to
	// put it and is unaffected.
	ECCUncorrected Fault = "ecc-uncorrected"
	// Throttle is a board that throttled under load: a device runner reports
	// throttle events (where its vendor's API exposes them) and a sustained
	// clock below the soak's floor.
	Throttle Fault = "throttle"
	// DegradedLink is a fabric link that went down DURING the observation
	// window: one InfiniBand port's link_downed counter rises and the port
	// leaves ACTIVE, or, on a node with no InfiniBand, the Ethernet
	// interface's carrier_down_count rises. It lands when Advance is called.
	DegradedLink Fault = "degraded-link"
	// Straggler is one device behind its peers under load: the LAST visible
	// device reads, for every figure its runner prints a peer spread of, the
	// value a throttled board reads (half the healthy figure where the unit
	// has no throttled value), while its peers read healthy. The runner's
	// worst-device fold therefore reports the straggler, and the peer spread
	// is large. A node with one visible device has no peers and is unaffected.
	Straggler Fault = "straggler"
)

// Faults is every fault, for tables.
var Faults = []Fault{LostDevice, ECCUncorrected, Throttle, DegradedLink, Straggler}

// Node is one simulated machine, written under Root.
type Node struct {
	Part   Part
	Root   string
	faults map[Fault]bool
	// buses are the PCI addresses of the accelerators, in index order,
	// INCLUDING a lost one (which is absent from sysfs but keeps its slot).
	buses []string
}

// Build writes a simulated node for part under root.
func Build(root string, part Part, faults ...Fault) (*Node, error) {
	n := &Node{Part: part, Root: root, faults: map[Fault]bool{}}
	for _, f := range faults {
		n.faults[f] = true
	}
	for i := 0; i < part.GPUs; i++ {
		n.buses = append(n.buses, gpuBus(part, i))
	}
	if err := n.write(); err != nil {
		return nil, fmt.Errorf("simdevice: building %s: %w", part.Name, err)
	}
	return n, nil
}

// Has reports whether f was injected.
func (n *Node) Has(f Fault) bool { return n.faults[f] }

// SysfsRoot, ProcRoot and EtcRoot are the roots a probe reads instead of
// /sys, /proc and /etc.
func (n *Node) SysfsRoot() string { return filepath.Join(n.Root, "sys") }
func (n *Node) ProcRoot() string  { return filepath.Join(n.Root, "proc") }
func (n *Node) EtcRoot() string   { return filepath.Join(n.Root, "etc") }

// KernLog is a kernel log file with nothing alarming in it.
func (n *Node) KernLog() string { return filepath.Join(n.Root, "var", "log", "kern.log") }

// NvidiaSMI is the path of the node's nvidia-smi. On a node with no NVIDIA
// driver nothing is there, which is how a probe finds no NVML.
func (n *Node) NvidiaSMI() string { return filepath.Join(n.Root, "usr", "bin", "nvidia-smi") }

// Visible is how many accelerators a runner on this node can see.
func (n *Node) Visible() int {
	if n.Has(LostDevice) {
		return n.Part.GPUs - 1
	}
	return n.Part.GPUs
}

// lostIndex is the index of the lost GPU, or -1.
func (n *Node) lostIndex() int {
	if !n.Has(LostDevice) {
		return -1
	}
	if n.Part.GPUs > 1 {
		return 1
	}
	return 0
}

// VisibleBuses are the PCI addresses of the accelerators a runner can see.
func (n *Node) VisibleBuses() []string {
	var out []string
	for i, b := range n.buses {
		if i != n.lostIndex() {
			out = append(out, b)
		}
	}
	return out
}

// gpuBus is the PCI address of accelerator i. GB10's is the address measured
// on one (000f:01:00.0); everything else is a plausible baseboard layout.
func gpuBus(p Part, i int) string {
	if p.Name == "gb10" {
		return "000f:01:00.0"
	}
	return fmt.Sprintf("0000:%02x:00.0", 0x18+i*0x10)
}

// Advance applies the events that happen DURING an observation window. A
// probe that samples twice (host-health) calls it between its samples.
func (n *Node) Advance() error {
	if !n.Has(DegradedLink) {
		return nil
	}
	sys := n.SysfsRoot()
	if n.Part.IBPorts > 0 {
		port := filepath.Join(sys, "class", "infiniband", "mlx5_0", "ports", "1")
		if err := bump(filepath.Join(port, "counters", "link_downed")); err != nil {
			return err
		}
		return writeFile(filepath.Join(port, "state"), "1: DOWN\n")
	}
	ifdir := filepath.Join(sys, "class", "net", ethName)
	if err := bump(filepath.Join(ifdir, "carrier_down_count")); err != nil {
		return err
	}
	return writeFile(filepath.Join(ifdir, "operstate"), "down\n")
}

const ethName = "enp1s0f0np0"

func bump(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return err
	}
	return writeFile(path, strconv.FormatInt(v+1, 10)+"\n")
}

func (n *Node) write() error {
	steps := []func() error{n.writeHost, n.writeGPUs, n.writeNICs}
	if n.Part.VendorID == VendorNVIDIA {
		steps = append(steps, n.writeNVML)
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) writeHost() error {
	files := map[string]string{
		filepath.Join(n.ProcRoot(), "meminfo"):                    "MemTotal:       2113929216 kB\nMemFree:        2000000000 kB\n",
		filepath.Join(n.ProcRoot(), "sys", "kernel", "osrelease"): "6.8.0-simdevice\n",
		filepath.Join(n.EtcRoot(), "os-release"):                  "NAME=\"Ubuntu\"\nPRETTY_NAME=\"Ubuntu 24.04 LTS (simulated)\"\n",
		n.KernLog():                                               "",
	}
	return writeAll(files)
}

// writeGPUs writes each accelerator's PCI device, its driver binding, its DRM
// card and render node, and on an AMD part with ECC its RAS counters.
func (n *Node) writeGPUs() error {
	sys := n.SysfsRoot()
	driver := "nvidia"
	if n.Part.VendorID == VendorAMD {
		driver = "amdgpu"
	}
	if err := os.MkdirAll(filepath.Join(sys, "bus", "pci", "drivers", driver), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(sys, "class", "drm"), 0o755); err != nil {
		return err
	}
	if n.Part.VendorID == VendorAMD {
		// The driver's default: RAS on wherever the ASIC has it (auto).
		if err := writeFile(filepath.Join(sys, "module", "amdgpu", "parameters", "ras_enable"), "-1\n"); err != nil {
			return err
		}
	}
	for i, bus := range n.buses {
		lost := i == n.lostIndex()
		dev := filepath.Join(sys, "bus", "pci", "devices", bus)
		files := map[string]string{
			filepath.Join(dev, "vendor"):              fmt.Sprintf("0x%04x\n", n.Part.VendorID),
			filepath.Join(dev, "device"):              fmt.Sprintf("0x%04x\n", n.Part.DeviceID),
			filepath.Join(dev, "class"):               n.Part.Class + "\n",
			filepath.Join(dev, "numa_node"):           strconv.Itoa(i*2/max(n.Part.GPUs, 1)) + "\n",
			filepath.Join(dev, "current_link_speed"):  "32.0 GT/s PCIe\n",
			filepath.Join(dev, "current_link_width"):  "16\n",
			filepath.Join(dev, "max_link_speed"):      "32.0 GT/s PCIe\n",
			filepath.Join(dev, "max_link_width"):      "16\n",
			filepath.Join(dev, "aer_dev_correctable"): aerCorrectable,
			filepath.Join(dev, "aer_dev_nonfatal"):    aerUncorrectable,
			filepath.Join(dev, "aer_dev_fatal"):       aerUncorrectable,
		}
		// An AMD part with no ECC (an APU's LPDDR5X) has no RAS block, so no
		// ras/ directory at all.
		if n.Part.VendorID == VendorAMD && n.Part.ECC && !lost {
			ue := 0
			if i == 0 && n.Has(ECCUncorrected) {
				ue = 2
			}
			for _, block := range []string{"umc", "gfx", "sdma", "mmhub"} {
				v := 0
				if block == "umc" {
					v = ue
				}
				files[filepath.Join(dev, "ras", block+"_err_count")] = fmt.Sprintf("ue: %d\nce: 0\n", v)
			}
		}
		if err := writeAll(files); err != nil {
			return err
		}
		if err := os.Symlink(filepath.Join("..", "..", "..", "bus", "pci", "drivers", driver),
			filepath.Join(dev, "driver")); err != nil {
			return err
		}
		card, render := fmt.Sprintf("card%d", i), fmt.Sprintf("renderD%d", 128+i)
		for _, d := range []string{card, render} {
			if err := os.MkdirAll(filepath.Join(dev, "drm", d), 0o755); err != nil {
				return err
			}
		}
		// As in real sysfs: class/drm/cardN is the device's own drm/cardN, and
		// cardN/device leads back to the PCI device.
		if err := os.Symlink(filepath.Join("..", ".."), filepath.Join(dev, "drm", card, "device")); err != nil {
			return err
		}
		if err := os.Symlink(filepath.Join("..", "..", "bus", "pci", "devices", bus, "drm", card),
			filepath.Join(sys, "class", "drm", card)); err != nil {
			return err
		}
	}
	return nil
}

// The kernel's AER file shapes, all zero.
const (
	aerCorrectable   = "RxErr 0\nBadTLP 0\nBadDLLP 0\nRollover 0\nTimeout 0\nNonFatalErr 0\nCorrIntErr 0\nHeaderOF 0\nTOTAL_ERR_COR 0\n"
	aerUncorrectable = "Undefined 0\nDLP 0\nSDES 0\nTLP 0\nFCP 0\nCmpltTO 0\nCmpltAbrt 0\nUnxCmplt 0\nRxOF 0\nMalfTLP 0\nECRC 0\nUnsupReq 0\nACSViol 0\nTOTAL_ERR_FATAL 0\n"
)

// writeNICs writes the node's fabric: IBPorts InfiniBand HCAs, each with its
// IPoIB interface, or one Ethernet interface when there are none.
func (n *Node) writeNICs() error {
	sys := n.SysfsRoot()
	if err := os.MkdirAll(filepath.Join(sys, "bus", "pci", "drivers", "mlx5_core"), 0o755); err != nil {
		return err
	}
	type nic struct{ ifname, hca, class string }
	var nics []nic
	if n.Part.IBPorts == 0 {
		nics = append(nics, nic{ethName, "", "0x020000"})
	}
	for i := 0; i < n.Part.IBPorts; i++ {
		nics = append(nics, nic{fmt.Sprintf("ibp%ds0", 0x0c+i*0x10), fmt.Sprintf("mlx5_%d", i), "0x020700"})
	}
	for i, c := range nics {
		bus := fmt.Sprintf("0000:%02x:00.1", 0x0c+i*0x10)
		dev := filepath.Join(sys, "bus", "pci", "devices", bus)
		ifdir := filepath.Join(sys, "class", "net", c.ifname)
		linkType, speed := "1", "400000"
		if c.hca != "" {
			linkType = "32"
		}
		files := map[string]string{
			filepath.Join(dev, "vendor"):                   "0x15b3\n",
			filepath.Join(dev, "device"):                   "0x1021\n",
			filepath.Join(dev, "class"):                    c.class + "\n",
			filepath.Join(ifdir, "type"):                   linkType + "\n",
			filepath.Join(ifdir, "operstate"):              "up\n",
			filepath.Join(ifdir, "carrier_down_count"):     "0\n",
			filepath.Join(ifdir, "speed"):                  speed + "\n",
			filepath.Join(ifdir, "mtu"):                    "4092\n",
			filepath.Join(ifdir, "address"):                fmt.Sprintf("02:00:00:00:00:%02x\n", i),
			filepath.Join(dev, "net", c.ifname, "ifindex"): strconv.Itoa(10+i) + "\n",
		}
		if c.hca != "" {
			port := filepath.Join(sys, "class", "infiniband", c.hca, "ports", "1")
			files[filepath.Join(port, "state")] = "4: ACTIVE\n"
			files[filepath.Join(port, "phys_state")] = "5: LinkUp\n"
			files[filepath.Join(port, "rate")] = "400 Gb/sec (4X NDR)\n"
			files[filepath.Join(port, "link_layer")] = "InfiniBand\n"
			for _, ctr := range []string{"link_downed", "link_error_recovery", "symbol_error",
				"port_rcv_errors", "local_link_integrity_errors", "excessive_buffer_overrun_errors"} {
				files[filepath.Join(port, "counters", ctr)] = "0\n"
			}
		}
		if err := writeAll(files); err != nil {
			return err
		}
		if err := os.Symlink(filepath.Join("..", "..", "..", "bus", "pci", "drivers", "mlx5_core"),
			filepath.Join(dev, "driver")); err != nil {
			return err
		}
		if err := os.Symlink(filepath.Join("..", "..", "..", "bus", "pci", "devices", bus),
			filepath.Join(ifdir, "device")); err != nil {
			return err
		}
		if c.hca != "" {
			if err := os.Symlink(filepath.Join("..", "..", "..", "bus", "pci", "devices", bus),
				filepath.Join(sys, "class", "infiniband", c.hca, "device")); err != nil {
				return err
			}
		}
	}
	return nil
}

// The NVML-shaped tree: nvml/<index>/<nvidia-smi field name>, one file each.
// The nvidia-smi stand-in answers --query-gpu from it, so a field this tree
// does not hold is one this "driver" does not know, and the stand-in rejects
// the whole query the way nvidia-smi does.
func (n *Node) nvmlDir() string { return filepath.Join(n.Root, "nvml") }

func (n *Node) writeNVML() error {
	files := map[string]string{}
	for i, bus := range n.buses {
		f := map[string]string{
			"index":           strconv.Itoa(i),
			"name":            n.Part.Model,
			"pci.bus_id":      strings.ToUpper("0000" + bus),
			"driver_version":  "580.82.09",
			"temperature.gpu": "41",
			"power.draw":      "95.50",
			// The retired-pages API does not exist after Ampere, and the
			// driver says so per GPU.
			"retired_pages.single_bit_ecc.count": "[N/A]",
			"retired_pages.double_bit.count":     "[N/A]",
			"retired_pages.pending":              "[N/A]",
			"pcie.replay.counter":                "0",
			"clocks_event_reasons.active":        "0x0000000000000000",
		}
		ecc := map[string]string{
			"ecc.mode.current":                       "Enabled",
			"ecc.errors.uncorrected.aggregate.total": "0",
			"ecc.errors.corrected.aggregate.total":   "0",
			"ecc.errors.uncorrected.volatile.total":  "0",
			"remapped_rows.correctable":              "0",
			"remapped_rows.uncorrectable":            "0",
			"remapped_rows.pending":                  "No",
			"remapped_rows.failure":                  "No",
		}
		for k, v := range ecc {
			if !n.Part.ECC {
				v = "[N/A]" // GB10: no ECC subsystem NVML can see
			}
			f[k] = v
		}
		if i == 0 && n.Part.ECC && n.Has(ECCUncorrected) {
			f["ecc.errors.uncorrected.aggregate.total"] = "2"
		}
		if n.Has(Throttle) {
			f["clocks_event_reasons.active"] = "0x0000000000000040" // HW thermal slowdown
			f["temperature.gpu"] = "92"
		}
		for k, v := range f {
			files[filepath.Join(n.nvmlDir(), strconv.Itoa(i), k)] = v + "\n"
		}
	}
	if lost := n.lostIndex(); lost >= 0 {
		files[filepath.Join(n.nvmlDir(), strconv.Itoa(lost), "lost")] = "\n"
	}
	if err := writeAll(files); err != nil {
		return err
	}
	return writeExec(n.NvidiaSMI(), nvidiaSMIScript(n.nvmlDir()))
}

// nvidiaSMIScript answers `nvidia-smi --query-gpu=a,b,c --format=csv,...`
// from the NVML-shaped tree, one CSV row per GPU in index order.
//
// A lost GPU behaves as one does: nvidia-smi cannot get a handle to it, says
// so on stderr, and exits 15 having printed the GPUs it could reach.
func nvidiaSMIScript(nvml string) string {
	return `#!/bin/sh
# nvidia-smi stand-in written by internal/simdevice. Answers --query-gpu only.
nvml='` + nvml + `'
q=
for a in "$@"; do
	case $a in
	--query-gpu=*) q=${a#--query-gpu=} ;;
	esac
done
if [ -z "$q" ]; then
	echo "simulated nvidia-smi: only --query-gpu is simulated" >&2
	exit 2
fi
status=0
i=0
while [ -d "$nvml/$i" ]; do
	if [ -f "$nvml/$i/lost" ]; then
		IFS= read -r bus <"$nvml/$i/pci.bus_id"
		echo "Unable to determine the device handle for GPU$bus: Unknown Error" >&2
		status=15
		i=$((i + 1))
		continue
	fi
	line=
	old_ifs=$IFS
	IFS=,
	for f in $q; do
		if [ ! -f "$nvml/$i/$f" ]; then
			IFS=$old_ifs
			echo "Field \"$f\" is not a valid field to query." >&2
			exit 2
		fi
		IFS= read -r v <"$nvml/$i/$f"
		if [ -z "$line" ]; then line=$v; else line="$line, $v"; fi
	done
	IFS=$old_ifs
	echo "$line"
	i=$((i + 1))
done
exit $status
`
}

func writeAll(files map[string]string) error {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := writeFile(p, files[p]); err != nil {
			return err
		}
	}
	return nil
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func writeExec(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o755)
}
