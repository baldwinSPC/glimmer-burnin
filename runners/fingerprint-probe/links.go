// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Link width, link speed and port state (#718, #724).
//
// A GPU trained at x8 or Gen3, or a 400G port that came up at 100G, shows in a
// load test only as a bandwidth number a little lower than its peers. The
// kernel states it outright, in files nobody reads, and this file reads them.
//
// THIS FILE HOLDS NO EXPECTATIONS. The PCIe half compares a link with the
// lower of what the device advertises (LnkCap) and what the port it hangs off
// advertises (the slot), which are facts about that hardware. It counts, per
// class (GPU and accelerator, NIC, NVMe, other), the links below that in width
// or speed, and separately the links it could not judge: an unreadable figure
// is counted as unknown and the default gate fails on it (fail closed). The
// port half reports observed rates and states as numbers a profile threshold
// can gate; the one expectation it accepts is a rate the profile hands it
// through FINGERPRINT_PROBE_EXPECTED_PORT_GBPS (spec.runner.env). Nothing here
// knows what a platform's ports are supposed to run at.
//
// A value that could not be read is "n/a", never zero: a zero would pass an
// `Equal 0` gate on a host nobody looked at, and the default Required
// applicability turns n/a into a failed gate rather than a pass.
//
// How this relates to host-health (#815). host-health reads the GPUs through
// the vendor tool or driver and emits pcieLinkWidthDeficit and
// pcieLinkGenDeficit, a per-GPU deficit taken as the worst device. This file
// reads the PCI sysfs files with no driver and no vendor tool, covers NICs and
// NVMe and other devices as well, and emits COUNTS of degraded devices under
// different names (pcie<Class>LinksDegraded, pcieLinksDegraded), so a profile running both
// kinds gets two independent readings of the GPUs rather than one name
// overwritten by the other. A GPU gate on either is sound; they agree unless
// the driver and sysfs disagree, which is itself worth knowing.

// EnvExpectedPortGbps names the rate, in Gbps, every counted port is expected
// to run at. Unset means no expectation and portsBelowExpectedSpeed is not
// emitted: a gate on a metric nobody emitted fails closed, which is correct for
// a profile that asked for a comparison it did not supply a value for.
const envExpectedPortGbps = "FINGERPRINT_PROBE_EXPECTED_PORT_GBPS"

// envExpectedPCIeWidth is a compact per-device expectation from the profile:
// comma-separated <PCI address prefix>=<lanes>, longest prefix wins, e.g.
// "0000:3b=16,0000:5e=16". Unset means pcieLinksBelowExpectedWidth is not
// emitted. A malformed list is logged and also not emitted.
const envExpectedPCIeWidth = "FINGERPRINT_PROBE_EXPECTED_PCIE_WIDTH"

// envPortExclude is an optional comma-separated list of glob patterns on
// interface and InfiniBand device names ("eno*,mlx5_bond*") to leave out of
// every port metric: a management NIC is not a fabric port.
const envPortExclude = "FINGERPRINT_PROBE_PORT_EXCLUDE"

// detailLimit bounds how many devices the detail labels name. metric() cuts a
// value at 300 bytes anyway; naming the first few keeps the cut off a device.
const detailLimit = 6

func reportLinks(sysfs string) {
	for _, m := range readLinks(sysfs, loadLinkConfig()) {
		metric(m.key, m.val)
	}
}

func readLinks(sysfs string, cfg linkConfig) []kv {
	out := pcieLinks(sysfs, cfg)
	return append(out, portLinks(sysfs, cfg)...)
}

// --- PCIe ---

// pcieClass is a class of device whose link is counted. Every key is spelled
// out rather than built from an infix, so the conformance matrix and the
// reference scan find each one as a literal in this source.
type pcieClass struct {
	label                   string
	degradedKey, unknownKey string
	speedKey                string // speed below the device's own maximum: evidence
	core                    bool   // also covered by the upstream, AER and expected-width metrics
	// widthOnly: the degraded count judges width alone, and only the width
	// figures can make a link unknown. Speed is still read and reported (see
	// gpuIdleSpeed), but is not judged here.
	widthOnly bool
}

// GPUs and accelerators lower their PCIe link speed when idle to save power
// (NVIDIA documents the link generation dropping at idle and rising under
// load; the PCIe Base Specification permits any component to change link speed
// autonomously, which Link Control 2's Hardware Autonomous Speed Disable bit
// exists to switch off). fingerprint-probe reads the link once, at idle, so a
// GPU's speed here is not a fault: the GPU class is judged on WIDTH, which does
// not move at idle, and its speed is gated under load by pcie-link-soak
// (pcieLinkDowngrades), which reads the link while a copy is in flight.
// pcieGpuLinkSpeedBelowExpected and pcieGpuLinkSpeedDetail report the idle
// speed as evidence.

var pcieClasses = []pcieClass{
	// Display (0x03xx) and processing accelerators (0x12xx): every GPU and
	// accelerator, whichever it is.
	{"gpu", "pcieGpuLinksDegraded", "pcieGpuLinksUnknown", "pcieGpuLinkSpeedBelowMax", true, true},
	// NICs and NVMe controllers are judged on width and speed: ASPM's L0s and
	// L1 are low-power link states that keep the trained speed, and neither
	// class is documented to retrain to a lower speed at idle the way GPUs are.
	{"nic", "pcieNicLinksDegraded", "pcieNicLinksUnknown", "pcieNicLinkSpeedBelowMax", true, false},
	// 0x0108 is a non-volatile memory controller; 0x010802 is NVMe.
	{"nvme", "pcieNvmeLinksDegraded", "pcieNvmeLinksUnknown", "pcieNvmeLinkSpeedBelowMax", true, false},
	// Everything else with a link: storage HBAs, DPUs and FPGAs that present
	// as something other than a NIC, USB and SATA controllers. Bridges and
	// ports (0x06xx) are not counted: a port is the other end of a device's
	// link, read as that device's slot cap, and an empty root port has no link
	// to train. Reported, NOT gated by default: platform-internal functions
	// (chipset and SoC devices, devices parked in a low-power state) report
	// link figures that are odd or unreadable on healthy hosts.
	{"other", "pcieOtherLinksDegraded", "pcieOtherLinksUnknown", "pcieOtherLinkSpeedBelowMax", false, false},
}

// pcieClassOf returns the index into pcieClasses for a sysfs class value, or
// -1 for a bridge.
func pcieClassOf(class string) int {
	c := strings.ToLower(class)
	switch {
	case strings.HasPrefix(c, "0x03"), strings.HasPrefix(c, "0x12"):
		return 0
	case strings.HasPrefix(c, "0x02"):
		return 1
	case strings.HasPrefix(c, "0x010802"):
		return 2
	case strings.HasPrefix(c, "0x06"):
		return -1
	}
	return 3
}

type pcieLink struct {
	curW, maxW       int
	curGT, maxGT     float64
	widthOK, speedOK bool
}

func (l pcieLink) widthDegraded() bool { return l.widthOK && l.curW < l.maxW }
func (l pcieLink) speedDegraded() bool { return l.speedOK && l.curGT < l.maxGT }

// linkState is what one device's link was found to be.
type linkState int

const (
	// linkNone: positively established that the function has no link of its
	// own to judge. Not counted anywhere.
	linkNone linkState = iota
	linkOK
	linkDegraded
	// linkUnknown: the function has a link and some figure needed to judge it
	// could not be read. Counted, and the default gate FAILS on it.
	linkUnknown
)

// linkVerdict is one device's link against what it is expected to train at.
//
// EXPECTED is the lower of the device's own maximum (LnkCap: max_link_width,
// max_link_speed) and the cap of the port it hangs off (the upstream bridge's
// max_link_width and max_link_speed, which is the slot). A Gen5 x16 card in a
// Gen4 x8 slot trains at Gen4 x8 and is not degraded; the same card at x4 in
// that slot is.
type linkVerdict struct {
	state        linkState
	curW, expW   int
	curGT, expGT float64
	why          string // for linkUnknown and linkNone: what could not be read, or why there is no link
	own          pcieLink
	// offPCIe: linkNone because the port above has no trained link while the
	// device still answers, so the device is reached some other way.
	offPCIe bool
	// speedKnown and speedBelow: current speed against the expected speed,
	// whether or not the class judges speed.
	speedKnown, speedBelow bool
}

// assessLink judges one device's link. It never returns linkOK or linkDegraded
// on a figure it did not read, and returns linkNone only for the four cases
// the kernel itself establishes:
//
//   - a virtual function (physfn present): it has no link of its own and
//     shares its physical function's, which is counted;
//   - a VGA or other-display (0x0300, 0x0380) or other-class function with none
//     of the four link files: the kernel creates them for every PCI Express
//     function, so their absence is the kernel saying it is conventional PCI
//     (the BMC's VGA behind its PCIe-to-PCI bridge). A 3D controller,
//     processing accelerator, NIC or NVMe controller without them is unknown
//     instead: those are PCI Express parts;
//   - a function on a root bus, with no upstream port, whose own capability
//     reads zero: an integrated endpoint, whose link registers are reserved;
//   - a function whose upstream port reports no trained link (0 lanes and no
//     speed) while the function's own four link figures still read: config
//     requests cannot cross a link that is not up, so the function is not
//     reached over that PCIe link at all. GB10's GPU is the case measured
//     (2026-12-28, both DGX Sparks): 000f:01:00.0 reads x1 of x16 at 2.5 GT/s
//     behind root port 000f:00:00.0, which reads 0 lanes and "Unknown" speed,
//     because the GPU is attached to the CPU by NVLink-C2C. Judged as a PCIe
//     link it is "x1 of x16" on every healthy GB10. A function that cannot be
//     read behind such a port is still unknown.
func assessLink(dir string, mayBeConventional, widthOnly bool) linkVerdict {
	if _, err := os.Lstat(filepath.Join(dir, "physfn")); err == nil {
		return linkVerdict{state: linkNone, why: "virtual function"}
	}
	var raw [4]string
	present := 0
	for i, f := range []string{"current_link_width", "max_link_width", "current_link_speed", "max_link_speed"} {
		b, err := os.ReadFile(filepath.Join(dir, f)) // #nosec G304 -- a fixed name under the sysfs root
		switch {
		case err == nil:
			raw[i] = strings.TrimSpace(string(b))
			present++
		case !os.IsNotExist(err):
			present++ // there, and unreadable: not evidence of absence
		}
	}
	if present == 0 {
		if mayBeConventional {
			return linkVerdict{state: linkNone, why: "no link attributes: conventional PCI"}
		}
		return linkVerdict{state: linkUnknown, why: "no link attributes"}
	}
	var l pcieLink
	var okCW, okMW, okCS, okMS bool
	l.curW, okCW = parseLinkWidth(raw[0])
	l.maxW, okMW = parseLinkWidth(raw[1])
	l.curGT, okCS = parseLinkSpeed(raw[2])
	l.maxGT, okMS = parseLinkSpeed(raw[3])
	l.widthOK, l.speedOK = okCW && okMW, okCS && okMS
	v := linkVerdict{own: l, curW: l.curW, curGT: l.curGT}

	up, bridged, err := upstreamPort(dir)
	if err != nil {
		v.state, v.why = linkUnknown, "topology unreadable"
		return v
	}
	if !bridged && raw[1] != "" && raw[3] != "" && !okMW && !okMS {
		v.state, v.why = linkNone, "integrated endpoint: no link capability"
		return v
	}
	if bridged && l.widthOK && l.speedOK && portHasNoLink(up) {
		v.state, v.offPCIe = linkNone, true
		v.why = "the port above (" + filepath.Base(up) + ") has no trained link, yet the device answers: not reached over PCIe"
		return v
	}
	var widthMissing, speedMissing []string
	for _, m := range []struct {
		ok   bool
		name string
		to   *[]string
	}{{okCW, "current width", &widthMissing}, {okMW, "max width", &widthMissing},
		{okCS, "current speed", &speedMissing}, {okMS, "max speed", &speedMissing}} {
		if !m.ok {
			*m.to = append(*m.to, m.name)
		}
	}
	v.expW, v.expGT = l.maxW, l.maxGT
	if bridged {
		bw, okBW := parseLinkWidth(readTrim(filepath.Join(up, "max_link_width")))
		bs, okBS := parseLinkSpeed(readTrim(filepath.Join(up, "max_link_speed")))
		if !okBW {
			widthMissing = append(widthMissing, filepath.Base(up)+" max width")
		} else if bw < v.expW {
			v.expW = bw
		}
		if !okBS {
			speedMissing = append(speedMissing, filepath.Base(up)+" max speed")
		} else if bs < v.expGT {
			v.expGT = bs
		}
	}
	v.speedKnown = len(speedMissing) == 0
	v.speedBelow = v.speedKnown && v.curGT < v.expGT
	missing := widthMissing
	if !widthOnly {
		missing = append(missing, speedMissing...)
	}
	if len(missing) > 0 {
		v.state, v.why = linkUnknown, "unreadable "+strings.Join(missing, ", ")
		return v
	}
	if v.curW < v.expW || (!widthOnly && v.speedBelow) {
		v.state = linkDegraded
	} else {
		v.state = linkOK
	}
	return v
}

// portHasNoLink reports whether the port at dir shows no negotiated link: its
// current width reads exactly 0 and its current speed is not a speed. Both must
// be read; a missing or unreadable file is not evidence of anything.
func portHasNoLink(dir string) bool {
	w, errW := os.ReadFile(filepath.Join(dir, "current_link_width"))  // #nosec G304 -- a fixed name under the sysfs root
	sp, errS := os.ReadFile(filepath.Join(dir, "current_link_speed")) // #nosec G304 -- a fixed name under the sysfs root
	if errW != nil || errS != nil {
		return false
	}
	_, speedOK := parseLinkSpeed(string(sp))
	return strings.TrimSpace(string(w)) == "0" && !speedOK
}

// speedText is "cur/expected GT/s", or "speed unreadable".
func (v linkVerdict) speedText() string {
	if !v.speedKnown {
		return "speed unreadable"
	}
	return trimFloat(v.curGT) + "/" + trimFloat(v.expGT) + " GT/s"
}

func pcieLinks(sysfs string, cfg linkConfig) []kv {
	base := filepath.Join(sysfs, "bus", "pci", "devices")
	entries, err := os.ReadDir(base)
	if err != nil {
		// Nothing was looked at, so nothing is zero. The degraded and unknown
		// counts are OMITTED, not n/a: "could not look" is not a declaration,
		// and an absent metric fails its gate under every applicability.
		var out []kv
		for _, c := range pcieClasses {
			out = append(out, kv{c.speedKey, notAvailable})
		}
		out = append(out, kv{"pcieGpuLinkSpeedBelowExpected", notAvailable}, kv{"pcieUpstreamLinksDegraded", notAvailable},
			kv{"pcieDevicesAerFatal", notAvailable}, kv{"pcieDevicesAerNonfatal", notAvailable},
			kv{"pcieAerCorrectableTotal", notAvailable})
		if cfg.widths != nil {
			out = append(out, kv{"pcieLinksBelowExpectedWidth", notAvailable})
		}
		return out
	}

	type tally struct{ degraded, unknown, speed, speedUnknown int }
	tallies := make([]tally, len(pcieClasses))
	var out []kv
	var detail, unknownDetail, upDetail, aerDetail, expDetail, gpuSpeedDetail []string
	gpuSpeedBelow, gpuSpeedUnknown := 0, 0
	upDegraded, upUnknown := 0, 0
	aerFatal, aerNonfatal, aerUnknown := 0, 0, 0
	var aerCor int64
	expBelow, expUnknown := 0, 0
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		class := readTrim(filepath.Join(dir, "class"))
		ci := pcieClassOf(class)
		if ci < 0 {
			continue
		}
		c := pcieClasses[ci]
		t := &tallies[ci]

		v := assessLink(dir, !c.core || isDisplay(class), c.widthOnly)
		if c.widthOnly && v.state != linkNone {
			switch {
			case !v.speedKnown:
				gpuSpeedUnknown++
			case v.speedBelow:
				gpuSpeedBelow++
				d := fmt.Sprintf("%s %s %s", e.Name(), c.label, v.speedText())
				gpuSpeedDetail = append(gpuSpeedDetail, d)
				logf("fingerprint-probe: PCIe link speed below expected at idle, not gated (pcie-link-soak judges it under load): %s (current/expected)", d)
			}
		}
		switch v.state {
		case linkDegraded:
			t.degraded++
			d := fmt.Sprintf("%s %s x%d/x%d %s", e.Name(), c.label, v.curW, v.expW, v.speedText())
			detail = append(detail, d)
			logf("fingerprint-probe: PCIe link degraded: %s (current/expected)", d)
		case linkNone:
			if v.offPCIe {
				logf("fingerprint-probe: PCIe link not judged: %s %s, %s", e.Name(), c.label, v.why)
			}
		case linkUnknown:
			t.unknown++
			d := fmt.Sprintf("%s %s %s", e.Name(), c.label, v.why)
			unknownDetail = append(unknownDetail, d)
			logf("fingerprint-probe: PCIe link not judged, counted unknown: %s", d)
		}
		if v.state != linkNone {
			switch {
			case !v.own.speedOK:
				t.speedUnknown++
			case v.own.speedDegraded():
				t.speed++
			}
		}
		if !c.core {
			continue
		}
		l := readPCIeLink(dir)

		// The upstream port: the bridge this device hangs off. Not for a
		// device the port has no link to (offPCIe): that port carries none of
		// its traffic, so its width says nothing about the device.
		if up, ok, _ := upstreamPort(dir); ok && !v.offPCIe {
			bl := readPCIeLink(up)
			switch {
			case !bl.widthOK:
				upUnknown++
			case bl.widthDegraded() || (l.widthOK && bl.curW < l.curW):
				upDegraded++
				upDetail = append(upDetail, fmt.Sprintf("%s %s behind %s x%d/x%d", e.Name(), c.label,
					filepath.Base(up), bl.curW, bl.maxW))
			}
		}

		// AER, per device. Counted per device so a fault is attributed to
		// a card, not a node.
		cor, fat, nonfat, aerOK := readAER(dir)
		switch {
		case !aerOK:
			aerUnknown++
		default:
			aerCor += cor
			if fat > 0 {
				aerFatal++
			}
			if nonfat > 0 {
				aerNonfatal++
			}
			if cor+fat+nonfat > 0 {
				aerDetail = append(aerDetail, fmt.Sprintf("%s %s cor=%d nonfatal=%d fatal=%d",
					e.Name(), c.label, cor, nonfat, fat))
			}
		}

		// The profile's own expectation for this device, by address prefix.
		if want, ok := cfg.widths.lookup(e.Name()); ok {
			switch {
			case !l.widthOK:
				expUnknown++
			case l.curW < want:
				expBelow++
				expDetail = append(expDetail, fmt.Sprintf("%s %s x%d, expected x%d", e.Name(), c.label, l.curW, want))
			}
		}
	}
	totalDegraded, totalUnknown := 0, 0
	for i, c := range pcieClasses {
		t := tallies[i]
		// Both counts are plain numbers: an unreadable device is in the
		// unknown count, which the default gate fails on, and never turns the
		// degraded count into an n/a a RequiredIfMeasurable gate would skip.
		out = append(out,
			kv{c.degradedKey, strconv.Itoa(t.degraded)},
			kv{c.unknownKey, strconv.Itoa(t.unknown)},
			kv{c.speedKey, countOrNA(t.speed, t.speedUnknown)})
		totalDegraded += t.degraded
		totalUnknown += t.unknown
	}
	out = append(out, kv{"pcieGpuLinkSpeedBelowExpected", countOrNA(gpuSpeedBelow, gpuSpeedUnknown)})
	out = append(out, kv{"pcieLinksDegraded", strconv.Itoa(totalDegraded)},
		kv{"pcieLinksUnknown", strconv.Itoa(totalUnknown)},
		kv{"pcieUpstreamLinksDegraded", countOrNA(upDegraded, upUnknown)},
		kv{"pcieDevicesAerFatal", countOrNA(aerFatal, aerUnknown)},
		kv{"pcieDevicesAerNonfatal", countOrNA(aerNonfatal, aerUnknown)})
	// The correctable total is a sum, and a sum over some of the devices is not
	// the total: any unreadable device makes it n/a.
	if aerUnknown > 0 {
		out = append(out, kv{"pcieAerCorrectableTotal", notAvailable})
	} else {
		out = append(out, kv{"pcieAerCorrectableTotal", strconv.FormatInt(aerCor, 10)})
	}
	if cfg.widths != nil {
		out = append(out, kv{"pcieLinksBelowExpectedWidth", countOrNA(expBelow, expUnknown)})
	}
	for _, d := range []struct {
		key   string
		items []string
	}{{"pcieLinkDetail", detail}, {"pcieLinkUnknownDetail", unknownDetail}, {"pcieUpstreamDetail", upDetail},
		{"pcieAerDetail", aerDetail}, {"pcieExpectedWidthDetail", expDetail},
		{"pcieGpuLinkSpeedDetail", gpuSpeedDetail}} {
		if len(d.items) > 0 {
			sort.Strings(d.items)
			out = append(out, kv{d.key, joinLimited(d.items)})
		}
	}
	return out
}

var pciAddrRe = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// upstreamPort resolves the device's sysfs symlink and returns the directory
// of the PCI device it sits under. The topology is in the path:
// .../0000:3a:00.0/0000:3b:00.0 is 3b:00.0 behind the bridge 3a:00.0. A device
// directly under a root complex (pciDDDD:BB) has no upstream port, and that is
// not an unknown: there is nothing to read. err is set when the path itself
// could not be resolved, which is.
func upstreamPort(dir string) (string, bool, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false, err
	}
	parent := filepath.Dir(real)
	if !pciAddrRe.MatchString(strings.ToLower(filepath.Base(parent))) {
		return "", false, nil
	}
	return parent, true, nil
}

// readAER reads the TOTAL_ERR_* line of each aer_dev_* file. All three must be
// readable: a device with some and not the others is unknown, not clean.
func readAER(dir string) (cor, fat, nonfat int64, ok bool) {
	var oks [3]bool
	cor, oks[0] = aerTotal(filepath.Join(dir, "aer_dev_correctable"), "TOTAL_ERR_COR")
	fat, oks[1] = aerTotal(filepath.Join(dir, "aer_dev_fatal"), "TOTAL_ERR_FATAL")
	nonfat, oks[2] = aerTotal(filepath.Join(dir, "aer_dev_nonfatal"), "TOTAL_ERR_NONFATAL")
	return cor, fat, nonfat, oks[0] && oks[1] && oks[2]
}

func aerTotal(path, key string) (int64, bool) {
	for _, line := range strings.Split(readTrim(path), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == key {
			n, err := strconv.ParseInt(f[1], 10, 64)
			return n, err == nil && n >= 0
		}
	}
	return 0, false
}

// widthExpectations is the profile's per-device expectation: PCI address prefix
// to the width a matching device must have trained at.
type widthExpectations map[string]int

// lookup uses the longest matching prefix, so "0000:3b" can set a default for a
// bus and "0000:3b:00.0" override one device.
func (w widthExpectations) lookup(addr string) (int, bool) {
	best, found, bestLen := 0, false, -1
	for p, v := range w {
		if strings.HasPrefix(strings.ToLower(addr), p) && len(p) > bestLen {
			best, found, bestLen = v, true, len(p)
		}
	}
	return best, found
}

// parseWidthExpectations reads "0000:3b=16,0000:5e=16". Any malformed entry
// rejects the whole list: a half-applied expectation would certify devices the
// profile meant to check.
func parseWidthExpectations(s string) (widthExpectations, error) {
	out := widthExpectations{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		n, err := strconv.Atoi(strings.TrimSpace(v))
		k = strings.ToLower(strings.TrimSpace(k))
		if !ok || k == "" || err != nil || n <= 0 {
			return nil, fmt.Errorf("%q is not <pci address prefix>=<width>", part)
		}
		out[k] = n
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no entries")
	}
	return out, nil
}

// linkConfig is everything the profile can hand this file. All of it is
// optional and none of it has a default.
type linkConfig struct {
	expectedGbps string
	widths       widthExpectations
	exclude      []string // glob patterns on interface and InfiniBand device names
}

func loadLinkConfig() linkConfig {
	cfg := linkConfig{expectedGbps: os.Getenv(envExpectedPortGbps)}
	if v := strings.TrimSpace(os.Getenv(envExpectedPCIeWidth)); v != "" {
		w, err := parseWidthExpectations(v)
		if err != nil {
			logf("fingerprint-probe: %s: %v; pcieLinksBelowExpectedWidth not emitted", envExpectedPCIeWidth, err)
		} else {
			cfg.widths = w
		}
	}
	for _, p := range strings.Split(os.Getenv(envPortExclude), ",") {
		if p = strings.TrimSpace(p); p != "" {
			if _, err := filepath.Match(p, ""); err != nil {
				logf("fingerprint-probe: %s: pattern %q is malformed and ignored", envPortExclude, p)
				continue
			}
			cfg.exclude = append(cfg.exclude, p)
		}
	}
	return cfg
}

func (c linkConfig) excluded(name string) bool {
	for _, p := range c.exclude {
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}

// countOrNA is the one rule for every count in this file: a positive count is a
// fact however many devices could not be read, but a zero is only a fact when
// every device was, so a zero with an unreadable device is "n/a".
func countOrNA(n, unknown int) string {
	if n == 0 && unknown > 0 {
		return notAvailable
	}
	return strconv.Itoa(n)
}

func readPCIeLink(dir string) pcieLink {
	var l pcieLink
	cw, ok1 := parseLinkWidth(readTrim(filepath.Join(dir, "current_link_width")))
	mw, ok2 := parseLinkWidth(readTrim(filepath.Join(dir, "max_link_width")))
	cs, ok3 := parseLinkSpeed(readTrim(filepath.Join(dir, "current_link_speed")))
	ms, ok4 := parseLinkSpeed(readTrim(filepath.Join(dir, "max_link_speed")))
	l.curW, l.maxW, l.widthOK = cw, mw, ok1 && ok2
	l.curGT, l.maxGT, l.speedOK = cs, ms, ok3 && ok4
	return l
}

func parseLinkWidth(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	// A device in a low-power state can report 0 or an "Unknown width"; neither
	// is a width.
	return n, err == nil && n > 0
}

// parseLinkSpeed reads "16.0 GT/s PCIe", with or without the kernel's
// " (downgraded)" suffix. "Unknown speed" is not a speed.
func parseLinkSpeed(s string) (float64, bool) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return v, err == nil && v > 0
}

// --- NIC and InfiniBand ports ---

var rateRe = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*Gb/sec(?:\s*\(([0-9]+)X)?`)

type port struct {
	name       string
	up         bool    // ethernet: operstate up; infiniband: state ACTIVE
	physUp     bool    // infiniband: phys_state LinkUp
	rateGbps   float64 // 0 when unreadable
	width      int     // infiniband lane count; 0 when unreadable
	rateKnown  bool
	widthKnown bool
}

func portLinks(sysfs string, cfg linkConfig) []kv {
	eth, ethOK := ethPorts(sysfs, cfg)
	ib, ibOK := ibPorts(sysfs, cfg)
	var out []kv

	if !ethOK {
		out = append(out, kv{"ethPortCount", notAvailable}, kv{"ethPortsDown", notAvailable},
			kv{"ethPortSpeedMinGbps", notAvailable})
	} else {
		down := 0
		for _, p := range eth {
			if !p.up {
				down++
			}
		}
		out = append(out, kv{"ethPortCount", strconv.Itoa(len(eth))}, kv{"ethPortsDown", strconv.Itoa(down)},
			kv{"ethPortSpeedMinGbps", minRate(eth, func(p port) bool { return p.up })})
	}
	var fabric []kv
	if !ibOK {
		fabric = []kv{{"fabricLinkPortCount", notAvailable}, {"fabricLinkPortsNotActive", notAvailable},
			{"fabricLinkPortsNotLinkUp", notAvailable}, {"fabricLinkRateMinGbps", notAvailable},
			{"fabricLinkWidthMin", notAvailable}}
	} else {
		notActive, notUp := 0, 0
		for _, p := range ib {
			if !p.up {
				notActive++
			}
			if !p.physUp {
				notUp++
			}
		}
		fabric = []kv{{"fabricLinkPortCount", strconv.Itoa(len(ib))},
			{"fabricLinkPortsNotActive", strconv.Itoa(notActive)}, {"fabricLinkPortsNotLinkUp", strconv.Itoa(notUp)},
			{"fabricLinkRateMinGbps", minRate(ib, func(p port) bool { return p.up })},
			{"fabricLinkWidthMin", minWidth(ib)}}
	}
	out = append(out, withDeprecatedIBNames(fabric, len(ib) > 0)...)

	if exp := strings.TrimSpace(cfg.expectedGbps); exp != "" {
		want, err := strconv.ParseFloat(exp, 64)
		if err != nil || want <= 0 || math.IsInf(want, 0) || math.IsNaN(want) {
			logf("fingerprint-probe: %s=%q is not a positive number of Gbps; portsBelowExpectedSpeed not emitted",
				envExpectedPortGbps, exp)
		} else {
			out = append(out, belowExpected(want, eth, ethOK, ib, ibOK)...)
		}
	}
	return out
}

// belowExpected counts ports that are down or run under the profile's rate. A
// port that is down has no speed and is below any expectation. A port that is
// up with an unreadable rate makes the count n/a unless something is already
// below: it may be fine, and "0" would say it was.
func belowExpected(want float64, eth []port, ethOK bool, ib []port, ibOK bool) []kv {
	if !ethOK && !ibOK {
		return []kv{{"portsBelowExpectedSpeed", notAvailable}}
	}
	n, unknown := 0, 0
	var detail []string
	for _, ps := range [][]port{eth, ib} {
		for _, p := range ps {
			switch {
			case !p.up:
				n++
				detail = append(detail, p.name+" down")
			case !p.rateKnown:
				unknown++
			case p.rateGbps < want:
				n++
				detail = append(detail, fmt.Sprintf("%s %s Gbps", p.name, trimFloat(p.rateGbps)))
			}
		}
	}
	out := []kv{{"portsBelowExpectedSpeed", countOrNA(n, unknown)}}
	if len(detail) > 0 {
		sort.Strings(detail)
		out = append(out, kv{"portDetail", fmt.Sprintf("below %s Gbps: %s", trimFloat(want), joinLimited(detail))})
	}
	return out
}

// minRate is the lowest rate among the ports counted by include, "n/a" when
// there is none to read: a node with every port down has no rate, and the
// ports-down count is what says so.
func minRate(ps []port, include func(port) bool) string {
	best, found := 0.0, false
	for _, p := range ps {
		if !include(p) {
			continue
		}
		if !p.rateKnown {
			// One unreadable rate means the minimum is unknown.
			return notAvailable
		}
		if !found || p.rateGbps < best {
			best, found = p.rateGbps, true
		}
	}
	if !found {
		return notAvailable
	}
	return trimFloat(best)
}

func minWidth(ps []port) string {
	best, found := 0, false
	for _, p := range ps {
		if !p.up {
			continue
		}
		if !p.widthKnown {
			return notAvailable
		}
		if !found || p.width < best {
			best, found = p.width, true
		}
	}
	if !found {
		return notAvailable
	}
	return strconv.Itoa(best)
}

// ethPorts lists physical Ethernet interfaces: ARPHRD_ETHER, with a backing
// device. Loopback, bridges, veth pairs and bonds have no device link and are
// not ports. The bool is false when the directory could not be read at all.
func ethPorts(sysfs string, cfg linkConfig) ([]port, bool) {
	base := filepath.Join(sysfs, "class", "net")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, false
	}
	var out []port
	for _, e := range entries {
		if cfg.excluded(e.Name()) {
			continue
		}
		dir := filepath.Join(base, e.Name())
		if readTrim(filepath.Join(dir, "type")) != "1" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "device")); err != nil {
			continue
		}
		p := port{name: e.Name(), up: readTrim(filepath.Join(dir, "operstate")) == "up"}
		// speed is Mb/s, and -1 (or an error on read) when the link is down or
		// the driver cannot say.
		if mbps, err := strconv.ParseFloat(readTrim(filepath.Join(dir, "speed")), 64); err == nil && mbps > 0 {
			p.rateGbps, p.rateKnown = mbps/1000, true
		}
		out = append(out, p)
	}
	return out, true
}

// ibPorts lists InfiniBand ports. RoCE ports (link_layer Ethernet) appear here
// too and are skipped: the same port is already an interface under class/net,
// and counting it twice would make every RoCE port two.
func ibPorts(sysfs string, cfg linkConfig) ([]port, bool) {
	base := filepath.Join(sysfs, "class", "infiniband")
	devs, err := os.ReadDir(base)
	if err != nil {
		return nil, false
	}
	var out []port
	for _, d := range devs {
		if cfg.excluded(d.Name()) {
			continue
		}
		ports, err := os.ReadDir(filepath.Join(base, d.Name(), "ports"))
		if err != nil {
			continue
		}
		for _, n := range ports {
			dir := filepath.Join(base, d.Name(), "ports", n.Name())
			if layer := readTrim(filepath.Join(dir, "link_layer")); layer != "InfiniBand" {
				continue
			}
			p := port{name: d.Name() + "/" + n.Name()}
			// "4: ACTIVE", "5: LinkUp".
			p.up = strings.HasSuffix(readTrim(filepath.Join(dir, "state")), "ACTIVE")
			p.physUp = strings.HasSuffix(readTrim(filepath.Join(dir, "phys_state")), "LinkUp")
			if m := rateRe.FindStringSubmatch(readTrim(filepath.Join(dir, "rate"))); m != nil {
				p.rateGbps, p.rateKnown = mustFloat(m[1]), true
				if m[2] != "" {
					p.width, p.widthKnown = int(mustFloat(m[2])), true
				}
			}
			out = append(out, p)
		}
	}
	return out, true
}

// deprecatedIBNames maps each fabric link metric to the InfiniBand-named key it
// was first reported under (#685). pkg/contract registers the fabricLink* names
// and keeps the ib* names as deprecated aliases, so a threshold on either reads
// the same value. The old keys are still reported, with the same value, on a
// node that has InfiniBand ports, so dashboards and stored queries built on
// them keep working; a node with none (an Ethernet fabric such as Ultra
// Ethernet, or RoCE only) reports the neutral names alone. A test holds this
// table to the contract's.
var deprecatedIBNames = map[string]string{
	"fabricLinkPortCount":          "ibPortCount",
	"fabricLinkPortsNotActive":     "ibPortsNotActive",
	"fabricLinkPortsNotLinkUp":     "ibPortsNotLinkUp",
	"fabricLinkRateMinGbps":        "ibPortRateMinGbps",
	"fabricLinkWidthMin":           "ibPortWidthMin",
	"fabricLinkSymbolErrorsDelta":  "ibSymbolErrorsDelta",
	"fabricLinkSymbolErrorsTotal":  "ibSymbolErrorsTotal",
	"fabricLinkErrorRecoveryDelta": "ibLinkErrorRecoveryDelta",
	"fabricLinkDownedDelta":        "ibLinkDownedDelta",
	"fabricLinkRcvErrorsDelta":     "ibPortRcvErrorsDelta",
}

// withDeprecatedIBNames returns out with, when haveIB, each fabric link metric
// repeated under its deprecated ib* name right after it.
func withDeprecatedIBNames(out []kv, haveIB bool) []kv {
	if !haveIB {
		return out
	}
	res := make([]kv, 0, 2*len(out))
	for _, m := range out {
		res = append(res, m)
		if old, ok := deprecatedIBNames[m.key]; ok {
			res = append(res, kv{old, m.val})
		}
	}
	return res
}

func mustFloat(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func trimFloat(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func joinLimited(items []string) string {
	if len(items) <= detailLimit {
		return strings.Join(items, "; ")
	}
	return strings.Join(items[:detailLimit], "; ") + fmt.Sprintf("; and %d more", len(items)-detailLimit)
}
