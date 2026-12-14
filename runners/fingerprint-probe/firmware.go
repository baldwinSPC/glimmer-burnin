// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Firmware inventory (#681, #709, #654): the BIOS, BMC, GPU VBIOS and InfoROM,
// NIC and NVMe firmware versions a node is running, read in-band. A node that
// passes every load test on a BIOS that predates a fleet-wide fix, or with one
// GPU on a different VBIOS from its seven siblings, is a node nothing else here
// would ever notice.
//
// THIS FILE HOLDS NO EXPECTED VERSION. It reports what the firmware says. Which
// versions are acceptable is a declared manifest (BurnInProfile
// spec.manifestRef, or `burnin run --manifest`), compared at verdict time by
// pkg/verdict.ApplyManifest, which turns each component into a gateable
// <metric>Conformant figure. The one judgement this file does make is internal
// to the node: a GPU, NIC or NVMe model running more than one firmware version
// on the same host is reported as a count (gpuVbiosMixed and friends), because
// "these identical parts disagree" needs no expectation at all. Disagreement
// ACROSS nodes is `burnin compare --firmware`.
//
// Version lists are the DISTINCT versions, sorted, comma-joined: a manifest's
// allowed set is checked per element, and a list that is the same on two nodes
// is byte-identical. nvmeFirmwareRevisions is the exception, in disk-io's
// format (controller=revision pairs), because both runners emit that name.
// Serials are never emitted, only a 16-hex SHA-256 digest, as for DIMMs and
// NVMe.
//
// A version that could not be read is "n/a", never omitted and never guessed:
// a default-Required gate on its conformance then fails closed, and
// RequiredIfMeasurable is the explicit way to excuse a node that cannot say.
// One unreadable device makes its whole class n/a: a partial list would certify
// the devices that answered and say nothing about the one that did not.
//
// Sources, and what each needs:
//   - /sys/class/dmi/id, the IPMI platform device, class/infiniband, class/nvme
//     and AMD's vbios_version: the read-only sysfs mount the runner already has.
//   - NVIDIA: nvidia-smi -q -x when the pod has it (the container toolkit
//     injects it when NVIDIA_VISIBLE_DEVICES is set and
//     NVIDIA_DRIVER_CAPABILITIES includes utility), which is the only source of
//     InfoROM, serial and board part number; otherwise the VBIOS from
//     /proc/driver/nvidia and InfoROM n/a.
//   - Ethernet NICs without an RDMA device: the ETHTOOL_GDRVINFO ioctl, which
//     names the interface in the pod's own network namespace, so it reaches
//     the host's NICs only under spec.runner.hostNetwork; otherwise n/a.

// firmwareSources are the two readers that are not files, injectable so the
// tests can stand in for them.
type firmwareSources struct {
	// nvidiaSMI returns `nvidia-smi -q -x` output; nil when there is no
	// nvidia-smi to run.
	nvidiaSMI func() ([]byte, error)
	// drvinfo is `ethtool -i` for one interface.
	drvinfo func(ifname string) (driver, firmware string, err error)
	// rocmRoot is where the host's /opt/rocm is mounted ("" when it is not).
	rocmRoot string
}

func liveFirmwareSources() firmwareSources {
	src := firmwareSources{drvinfo: readDrvinfo, rocmRoot: os.Getenv(rocmRootEnv)}
	if path, err := exec.LookPath("nvidia-smi"); err == nil {
		src.nvidiaSMI = func() ([]byte, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, path, "-q", "-x").Output()
		}
	}
	return src
}

// reportFirmware is the only entry point main.go needs.
func reportFirmware(sysfs string, devices []device) {
	procfs := strings.TrimSpace(os.Getenv("FINGERPRINT_PROBE_PROCFS"))
	if procfs == "" {
		procfs = defaultProcfs
	}
	for _, m := range readFirmware(sysfs, procfs, devices, liveFirmwareSources()) {
		metric(m.key, m.val)
	}
}

func readFirmware(sysfs, procfs string, devices []device, src firmwareSources) []kv {
	var out []kv
	label := func(k, v string) {
		if v != "" {
			out = append(out, kv{k, v})
		}
	}
	versions := func(k string, vs []string, ok bool) {
		if ok && len(vs) > 0 {
			out = append(out, kv{k, strings.Join(vs, ",")})
		} else {
			out = append(out, kv{k, notAvailable})
		}
	}
	count := func(k string, v int, ok bool) {
		if ok {
			out = append(out, kv{k, strconv.Itoa(v)})
		} else {
			out = append(out, kv{k, notAvailable})
		}
	}

	// --- SMBIOS via /sys/class/dmi/id. World-readable except the serials. ---
	dmi := filepath.Join(sysfs, "class", "dmi", "id")
	bios := dmiField(dmi, "bios_version")
	versions("biosVersion", nonEmpty(bios), bios != "")
	label("biosVendor", dmiField(dmi, "bios_vendor"))
	label("biosDate", dmiField(dmi, "bios_date"))
	label("systemVendor", dmiField(dmi, "sys_vendor"))
	label("systemProductName", dmiField(dmi, "product_name"))
	label("boardVendor", dmiField(dmi, "board_vendor"))
	label("boardName", dmiField(dmi, "board_name"))
	label("systemSerialDigest", serialDigest(dmiField(dmi, "product_serial")))
	label("boardSerialDigest", serialDigest(dmiField(dmi, "board_serial")))

	// --- BMC: the IPMI message handler's platform device. ---
	bmc, bmcOK := bmcFirmware(sysfs)
	versions("bmcFirmwareVersion", bmc, bmcOK)

	// --- GPUs: VBIOS for every vendor, InfoROM for NVIDIA. ---
	gpu := gpuFirmware(sysfs, procfs, devices, src.nvidiaSMI)
	versions("gpuVbiosVersions", gpu.vbios.versions(), gpu.vbios.ok && len(devices) > 0)
	count("gpuVbiosMixed", gpu.vbios.mixed(), gpu.vbios.ok)
	versions("gpuInforomVersions", gpu.inforom.versions(), gpu.inforom.ok && gpu.nvidia > 0)
	count("gpuInforomMixed", gpu.inforom.mixed(), gpu.inforom.ok && gpu.nvidia > 0)
	label("gpuSerialDigests", strings.Join(gpu.serials, ","))
	label("gpuBoardPartNumbers", strings.Join(sortedKeys(gpu.parts), ","))
	// UUIDs identify the device, not the model, so a swapped card changes the
	// list with no other field moving. Digested like serials: a UUID is a
	// stable device identity and does not belong in every delivered envelope.
	label("gpuUuidDigests", strings.Join(gpu.uuids, ","))
	label("driverVersion", gpu.driver)
	label("cudaVersion", gpu.cuda)

	// --- Kernel, amdgpu and ROCm (software.go). ---
	out = append(out, softwareVersions(sysfs, procfs, src.rocmRoot, devices)...)

	// --- NICs: RDMA devices and physical Ethernet interfaces. ---
	nic := nicFirmware(sysfs, src.drvinfo)
	versions("nicFirmwareVersions", nic.versions(), nic.ok)
	count("nicFirmwareMixed", nic.mixed(), nic.ok)

	// --- BIOS settings the OS can read back. ---
	out = append(out, biosSettings(sysfs)...)

	// --- NVMe controllers. ---
	nvme, pairs := nvmeFirmware(sysfs)
	versions("nvmeFirmwareRevisions", pairs, nvme.ok)
	count("nvmeFirmwareMixed", nvme.mixed(), nvme.ok)

	return out
}

// fwSet is one class of device: model -> distinct firmware versions.
type fwSet struct {
	byModel map[string]map[string]bool
	// ok is false when any device of the class could not be read, or when
	// the class has no device at all.
	ok bool
}

func newFWSet() fwSet { return fwSet{byModel: map[string]map[string]bool{}, ok: true} }

// cleanVersion keeps a version one element of a list: whitespace normalised,
// and the two list separators replaced.
func cleanVersion(v string) string {
	v = strings.Join(strings.Fields(v), " ")
	return strings.NewReplacer(",", ";", "=", "-").Replace(v)
}

func (s *fwSet) add(model, version string) {
	version = cleanVersion(version)
	if s.byModel[model] == nil {
		s.byModel[model] = map[string]bool{}
	}
	s.byModel[model][version] = true
}

func (s fwSet) versions() []string {
	all := map[string]bool{}
	for _, vs := range s.byModel {
		for v := range vs {
			all[v] = true
		}
	}
	return sortedKeys(all)
}

// mixed counts models carrying more than one firmware version. Different
// models legitimately differ, so a count over versions alone would fail a
// node with two NIC families on it.
func (s fwSet) mixed() int {
	n := 0
	for _, vs := range s.byModel {
		if len(vs) > 1 {
			n++
		}
	}
	return n
}

// unknownValue is how a reader says "no value": empty, or nvidia-smi's N/A.
func unknownValue(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.EqualFold(v, "n/a") || strings.EqualFold(v, "??.??.??.??.??")
}

type gpuInventory struct {
	vbios, inforom fwSet
	nvidia         int
	serials        []string
	uuids          []string
	parts          map[string]bool
	driver, cuda   string
}

func gpuFirmware(sysfs, procfs string, devices []device, nvidiaSMI func() ([]byte, error)) gpuInventory {
	g := gpuInventory{vbios: newFWSet(), inforom: newFWSet(), parts: map[string]bool{}}
	var smi map[string]smiGPU
	for _, d := range devices {
		if strings.EqualFold(d.VendorID, "0x10de") {
			g.nvidia++
		}
	}
	if g.nvidia > 0 && nvidiaSMI != nil {
		if raw, err := nvidiaSMI(); err != nil {
			logf("fingerprint-probe: nvidia-smi -q -x failed: %v", err)
		} else if log, err := parseSMI(raw); err != nil {
			logf("fingerprint-probe: nvidia-smi -q -x did not parse: %v", err)
		} else {
			smi = log.byAddress()
			if !unknownValue(log.DriverVersion) {
				g.driver = strings.TrimSpace(log.DriverVersion)
			}
			if !unknownValue(log.CudaVersion) {
				g.cuda = strings.TrimSpace(log.CudaVersion)
			}
		}
	}

	for _, d := range devices {
		var vbios, model string
		switch strings.ToLower(d.VendorID) {
		case "0x10de":
			if e, ok := smi[d.PCIAddress]; ok {
				vbios, model = e.VBIOS, e.ProductName
				if unknownValue(e.Inforom.Image) {
					g.inforom.ok = false
				} else {
					g.inforom.add(e.ProductName, e.Inforom.Image)
				}
				if dg := serialDigest(e.Serial); dg != "" && !unknownValue(e.Serial) {
					g.serials = append(g.serials, dg)
				}
				if dg := serialDigest(e.UUID); dg != "" && !unknownValue(e.UUID) {
					g.uuids = append(g.uuids, dg)
				}
				if !unknownValue(e.BoardPart) {
					g.parts[cleanVersion(e.BoardPart)] = true
				}
			} else {
				info := nvidiaInformation(filepath.Join(procfs, "driver", "nvidia", "gpus", d.PCIAddress, "information"))
				vbios, model = info["Video BIOS"], info["Model"]
				g.inforom.ok = false // NVML-only, and there is no nvidia-smi
			}
		case "0x1002":
			dir := filepath.Join(sysfs, "bus", "pci", "devices", d.PCIAddress)
			vbios = readTrim(filepath.Join(dir, "vbios_version"))
			if dg := serialDigest(readTrim(filepath.Join(dir, "serial_number"))); dg != "" {
				g.serials = append(g.serials, dg)
			}
			// amdgpu's unique_id is the GPU's own 64-bit identity, AMD's
			// counterpart of an NVIDIA UUID.
			if dg := serialDigest(readTrim(filepath.Join(dir, "unique_id"))); dg != "" {
				g.uuids = append(g.uuids, dg)
			}
		}
		if model == "" {
			model = d.VendorID + ":" + d.DeviceID
		}
		if unknownValue(vbios) {
			logf("fingerprint-probe: no VBIOS version readable for %s (vendor %s)", d.PCIAddress, d.VendorID)
			g.vbios.ok = false
			continue
		}
		g.vbios.add(model, vbios)
	}
	return g
}

// smiLog is the part of `nvidia-smi -q -x` this runner reads.
type smiLog struct {
	DriverVersion string   `xml:"driver_version"`
	CudaVersion   string   `xml:"cuda_version"`
	GPUs          []smiGPU `xml:"gpu"`
}

type smiGPU struct {
	ID          string `xml:"id,attr"`
	ProductName string `xml:"product_name"`
	Serial      string `xml:"serial"`
	UUID        string `xml:"uuid"`
	VBIOS       string `xml:"vbios_version"`
	BoardPart   string `xml:"board_part_number"`
	Inforom     struct {
		Image string `xml:"img_version"`
	} `xml:"inforom_version"`
}

// parseSMI decodes the XML. Its DOCTYPE names a DTD file, which encoding/xml
// never fetches.
func parseSMI(raw []byte) (smiLog, error) {
	var log smiLog
	err := xml.Unmarshal(raw, &log)
	return log, err
}

// byAddress keys the GPUs by sysfs-style PCI address: nvidia-smi writes
// "00000000:3B:00.0", sysfs "0000:3b:00.0".
func (l smiLog) byAddress() map[string]smiGPU {
	out := map[string]smiGPU{}
	for _, g := range l.GPUs {
		domain, rest, ok := strings.Cut(strings.ToLower(strings.TrimSpace(g.ID)), ":")
		if !ok || len(domain) < 4 {
			continue
		}
		out[domain[len(domain)-4:]+":"+rest] = g
	}
	return out
}

// nvidiaInformation parses /proc/driver/nvidia/gpus/<bus>/information, which
// the driver publishes world-readable as "Key:   value" lines.
func nvidiaInformation(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }() // read-only
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		if v = strings.TrimSpace(v); !unknownValue(v) {
			out[strings.TrimSpace(k)] = v
		}
	}
	return out
}

// nicFirmware reads one firmware version per NIC PCI function. An RDMA device
// (InfiniBand, or an Ethernet NIC in RoCE mode) has fw_ver in sysfs; a plain
// Ethernet interface is asked through the ethtool ioctl. A function reached
// both ways is counted once, from sysfs. ok is false with no NIC at all or any
// NIC unreadable.
func nicFirmware(sysfs string, drvinfo func(string) (string, string, error)) fwSet {
	s := newFWSet()
	type fn struct{ model, version, name string }
	fns := map[string]*fn{}
	var order []string
	put := func(addr string, f *fn) {
		if _, ok := fns[addr]; !ok {
			order = append(order, addr)
		}
		fns[addr] = f
	}

	ibDevs, _ := filepath.Glob(filepath.Join(sysfs, "class", "infiniband", "*"))
	sort.Strings(ibDevs)
	for _, d := range ibDevs {
		model := readTrim(filepath.Join(d, "hca_type"))
		if model == "" {
			model = readTrim(filepath.Join(d, "board_id"))
		}
		put(pciAddressOf(d, "ib:"), &fn{model: model, version: readTrim(filepath.Join(d, "fw_ver")), name: filepath.Base(d)})
	}

	netDevs, _ := filepath.Glob(filepath.Join(sysfs, "class", "net", "*"))
	sort.Strings(netDevs)
	for _, d := range netDevs {
		if readTrim(filepath.Join(d, "type")) != "1" {
			continue
		}
		if _, err := os.Stat(filepath.Join(d, "device")); err != nil {
			continue // loopback, bridges, veth, bonds: not a NIC
		}
		addr := pciAddressOf(d, "net:")
		if f, ok := fns[addr]; ok && !unknownValue(f.version) {
			continue
		}
		name := filepath.Base(d)
		f := &fn{name: name}
		driver, fw, err := drvinfo(name)
		if err != nil {
			logf("fingerprint-probe: ethtool drvinfo on %s: %v (the ioctl reaches host interfaces only with hostNetwork)", name, err)
		} else {
			f.version = fw
		}
		if driver == "" {
			driver = driverOf(filepath.Join(d, "device"))
		}
		f.model = driver + ":" + readTrim(filepath.Join(d, "device", "device"))
		put(addr, f)
	}

	for _, addr := range order {
		f := fns[addr]
		if unknownValue(f.version) {
			logf("fingerprint-probe: no firmware version readable for NIC %s (%s)", f.name, addr)
			s.ok = false
			continue
		}
		s.add(f.model, f.version)
	}
	if len(order) == 0 {
		s.ok = false
	}
	return s
}

// pciAddressOf resolves a class device's PCI function, or names the class
// device itself when its device link does not resolve to one.
func pciAddressOf(classDev, fallbackPrefix string) string {
	if dev, err := filepath.EvalSymlinks(filepath.Join(classDev, "device")); err == nil {
		if b := filepath.Base(dev); strings.Count(b, ":") == 2 {
			return b
		}
	}
	return fallbackPrefix + filepath.Base(classDev)
}

// nvmeFirmware returns the per-model set and the controller=revision pairs, in
// controller order, which is disk-io's nvmeFirmwareRevisions format.
func nvmeFirmware(sysfs string) (fwSet, []string) {
	s := newFWSet()
	ctrls, _ := filepath.Glob(filepath.Join(sysfs, "class", "nvme", "nvme*"))
	sort.Strings(ctrls)
	var pairs []string
	for _, c := range ctrls {
		version := readTrim(filepath.Join(c, "firmware_rev"))
		model := strings.Join(strings.Fields(readTrim(filepath.Join(c, "model"))), " ")
		if unknownValue(version) {
			logf("fingerprint-probe: no firmware_rev readable for %s", filepath.Base(c))
			s.ok = false
			continue
		}
		s.add(model, version)
		pairs = append(pairs, filepath.Base(c)+"="+cleanVersion(version))
	}
	if len(ctrls) == 0 {
		s.ok = false
	}
	return s, pairs
}

// bmcFirmware reads the BMC firmware revision the IPMI message handler
// publishes (from the BMC's Get Device ID response) on its platform device.
// Absent when no IPMI driver is bound, which is indistinguishable here from a
// node with no BMC, so both read n/a.
func bmcFirmware(sysfs string) ([]string, bool) {
	paths, _ := filepath.Glob(filepath.Join(sysfs, "bus", "platform", "devices", "ipmi_bmc.*", "firmware_revision"))
	seen := map[string]bool{}
	for _, p := range paths {
		v := readTrim(p)
		if v == "" {
			return nil, false
		}
		if aux := readTrim(filepath.Join(filepath.Dir(p), "aux_firmware_revision")); aux != "" {
			v += " aux " + aux
		}
		seen[v] = true
	}
	return sortedKeys(seen), len(seen) > 0
}

// dmiField reads one /sys/class/dmi/id attribute, whitespace-normalised, with
// commas replaced so a value can never be split as a list.
func dmiField(dir, name string) string {
	v := strings.Join(strings.Fields(readTrim(filepath.Join(dir, name))), " ")
	return strings.ReplaceAll(v, ",", ";")
}

func nonEmpty(v string) []string {
	if v == "" {
		return nil
	}
	return []string{v}
}

// placeholderSerials are what vendors leave in SMBIOS when nobody programmed a
// serial. Digesting one would make every such board look like the same board.
var placeholderSerials = map[string]bool{
	"to be filled by o.e.m.": true, "default string": true, "not specified": true,
	"system serial number": true, "none": true, "0": true, "0123456789": true,
	"n/a": true, "na": true, "unknown": true, "not applicable": true,
}

// serialDigest is the first 16 hex of SHA-256 over a serial, or "" for an
// unreadable or placeholder one.
func serialDigest(serial string) string {
	serial = strings.TrimSpace(serial)
	if serial == "" || placeholderSerials[strings.ToLower(serial)] {
		return ""
	}
	sum := sha256.Sum256([]byte(serial))
	return hex.EncodeToString(sum[:])[:16]
}
