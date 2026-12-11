// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// AMD per-card, per-block RAS over the test window (#664, #317).
//
// amd.go reads the node's lifetime uncorrected total into eccErrors. That
// answers "has this node ever had an uncorrectable error", summed across every
// block of every card, and it says nothing about WHICH card or block, nothing
// about deferred errors, nothing about pages the driver retired, and nothing
// about what happened while this runner watched. This file reads the same
// sysfs tree a second way and answers those, without amd-smi and without
// debugfs, so it keeps the runner's "links nothing, needs no privilege" shape.
//
// Every format below is the kernel's own, quoted from upstream source:
//
//   - ras/<block>_err_count: drivers/gpu/drm/amd/amdgpu/amdgpu_ras.c,
//     amdgpu_ras_sysfs_read. "ue: %lu\nce: %lu\n" for every block, plus
//     "de: %lu\n" (deferred) for the UMC block only. When the query is not
//     ready the file reads "Query currently inaccessible\n", which this runner
//     treats as unreadable rather than as zero.
//   - ras/gpu_vram_bad_pages: same file, DOC "AMDGPU RAS sysfs
//     gpu_vram_bad_pages Interface" and amdgpu_ras_sysfs_badpages_read. One
//     line per retired page, "0x%08x : 0x%08x : %1s\n" (pfn : size : flag),
//     flag R reserved, P pending reservation, F could not be reserved. No header.
//   - current_link_speed, current_link_width, max_link_speed, max_link_width:
//     drivers/pci/pci-sysfs.c (Documentation/ABI/testing/sysfs-bus-pci). Speed
//     is pci_speed_string(), e.g. "16.0 GT/s PCIe", or "Unknown"; width is
//     "%u".
//   - fw_version/<name>_fw_version: drivers/gpu/drm/amd/amdgpu/amdgpu_ucode.c,
//     FW_VERSION_ATTR, "0x%08x\n". vbios_version: amdgpu_atombios.c, "%s\n".
//
// The verdict rules, which are the point:
//
//   - A NEW uncorrectable or deferred error, or a NEW bad page, during the
//     window fails the node. Old ones are history this test did not observe and
//     are evidence (eccErrors still carries the lifetime total, as before).
//   - A PCIe link running below what both of its ends can do fails the node.
//   - An interface the driver does not expose on ANY card is declared `n/a`,
//     never a pass and never a zero. An interface present but unreadable, or
//     present on some cards and not others, is OMITTED, so a gate on it fails
//     closed.

// Runner-side keys this file gates on. pkg/runner normalises them to
// amdRasUncorrectedWindow, amdRasDeferredWindow, amdBadPagesWindow and
// amdPcieLinkDegraded, all registered Acceptance in pkg/contract.
const (
	keyAMDRASUncorrectedWindow = "amd_ras_uncorrected_window"
	keyAMDRASDeferredWindow    = "amd_ras_deferred_window"
	keyAMDBadPagesWindow       = "amd_bad_pages_window"
	keyAMDPCIeLinkDegraded     = "amd_pcie_link_degraded"
)

// rasBlockCounts is one block's counters. de is valid only when hasDE: the
// kernel prints it for UMC alone, and its absence elsewhere is not a zero.
type rasBlockCounts struct {
	ue, ce, de int64
	hasDE      bool
}

// amdLink is one card's PCIe link as sysfs reports it.
type amdLink struct {
	state counterState
	// curSpeed and capSpeed are GT/s; capSpeed and capWidth are the lower of
	// the device's own maximum and its upstream port's.
	curSpeed, capSpeed float64
	curWidth, capWidth int64
}

func (l amdLink) degraded() bool {
	return l.state == counterOK && (l.curSpeed < l.capSpeed || l.curWidth < l.capWidth)
}

func (l amdLink) String() string {
	return fmt.Sprintf("%g GT/s x%d < %g GT/s x%d", l.curSpeed, l.curWidth, l.capSpeed, l.capWidth)
}

// amdCardRAS is one amdgpu device's reading.
type amdCardRAS struct {
	id string // PCI address where resolvable, else the drm card name

	hasRAS bool // a ras/ directory exists
	rasOK  bool // every *_err_count file parsed, and there was at least one
	blocks map[string]rasBlockCounts

	badPagesState counterState
	badPages      int64

	link amdLink

	vbios string
	fw    map[string]string
}

// amdRASSample is every amdgpu card on the node, sorted by id.
type amdRASSample struct{ cards []amdCardRAS }

func (s amdRASSample) byID() map[string]amdCardRAS {
	m := make(map[string]amdCardRAS, len(s.cards))
	for _, c := range s.cards {
		m[c.id] = c
	}
	return m
}

// probeAMDRAS reads every amdgpu card's RAS blocks, bad pages, link and
// firmware under a sysfs root. Cards bound to another driver are skipped, the
// same rule amd.go uses.
func probeAMDRAS(sysfsRoot string) amdRASSample {
	var s amdRASSample
	cards, _ := filepath.Glob(filepath.Join(sysfsRoot, "class", "drm", "card*"))
	sort.Strings(cards)
	for _, card := range cards {
		device := filepath.Join(card, "device")
		if driverOfDevice(device) != amdDriver {
			continue
		}
		s.cards = append(s.cards, readAMDCard(filepath.Base(card), device))
	}
	sort.Slice(s.cards, func(i, j int) bool { return s.cards[i].id < s.cards[j].id })
	return s
}

func readAMDCard(cardName, device string) amdCardRAS {
	c := amdCardRAS{id: cardName, blocks: map[string]rasBlockCounts{}}
	resolved, err := filepath.EvalSymlinks(device)
	if err == nil && isPCIAddress(filepath.Base(resolved)) {
		c.id = filepath.Base(resolved)
	}

	rasDir := filepath.Join(device, "ras")
	if entries, err := os.ReadDir(rasDir); err == nil {
		c.hasRAS = true
		c.rasOK = true
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, rasSuffix) {
				continue
			}
			counts, ok := readRASBlock(filepath.Join(rasDir, name))
			if !ok {
				c.rasOK = false
				continue
			}
			c.blocks[strings.TrimSuffix(name, rasSuffix)] = counts
		}
		if len(c.blocks) == 0 {
			c.rasOK = false
		}
		c.badPagesState, c.badPages = countBadPages(filepath.Join(rasDir, badPagesFileName))
	} else {
		c.badPagesState = counterUnmeasurable
	}

	c.link = readAMDLink(device, resolved)

	c.vbios, _ = readSysfsString(filepath.Join(device, "vbios_version"))
	if fws, _ := filepath.Glob(filepath.Join(device, "fw_version", "*_fw_version")); len(fws) > 0 {
		c.fw = map[string]string{}
		for _, f := range fws {
			if v, ok := readSysfsString(f); ok {
				c.fw[strings.TrimSuffix(filepath.Base(f), "_fw_version")] = v
			}
		}
	}
	return c
}

// isPCIAddress matches the dddd:bb:dd.f form a PCI device directory carries.
func isPCIAddress(s string) bool {
	return len(s) == 12 && s[4] == ':' && s[7] == ':' && s[10] == '.'
}

// readRASBlock parses one <block>_err_count file. ue and ce are both required,
// as in amd.go; de is taken when present. Any other non-empty line, such as
// "Query currently inaccessible", makes the file unreadable: the kernel saying
// it could not answer is not a count of zero.
func readRASBlock(path string) (rasBlockCounts, bool) {
	var c rasBlockCounts
	b, err := os.ReadFile(path)
	if err != nil {
		return c, false
	}
	var haveUE, haveCE bool
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			return c, false
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || n < 0 {
			return c, false
		}
		switch strings.TrimSpace(key) {
		case "ue":
			c.ue, haveUE = n, true
		case "ce":
			c.ce, haveCE = n, true
		case "de":
			c.de, c.hasDE = n, true
		}
	}
	return c, haveUE && haveCE
}

// badPagesFileName is the kernel's per-card retired-page list.
const badPagesFileName = "gpu_vram_bad_pages"

// countBadPages counts the entries in a gpu_vram_bad_pages file, whatever
// their flag: a pending or unreservable page is as much a retired page as a
// reserved one. No file means the driver does not track bad pages on this card
// (unmeasurable); a line in an unknown shape makes the count unknown.
func countBadPages(path string) (counterState, int64) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return counterUnmeasurable, 0
	}
	if err != nil {
		return counterUnknown, 0
	}
	var n int64
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) != 3 || !strings.HasPrefix(strings.TrimSpace(fields[0]), "0x") {
			return counterUnknown, 0
		}
		switch strings.TrimSpace(fields[2]) {
		case "R", "P", "F":
			n++
		default:
			return counterUnknown, 0
		}
	}
	return counterOK, n
}

// readAMDLink reads the card's current link against its capability. The
// capability is the lower of the device's own maximum and its upstream port's
// maximum where that port exposes one: a Gen5 card in a Gen4 slot trained at
// Gen4 is running at what the link can do, not degraded.
func readAMDLink(device, resolved string) amdLink {
	_, errS := os.Stat(filepath.Join(device, "current_link_speed"))
	_, errW := os.Stat(filepath.Join(device, "current_link_width"))
	if os.IsNotExist(errS) && os.IsNotExist(errW) {
		return amdLink{state: counterUnmeasurable}
	}
	var l amdLink
	var ok [4]bool
	l.curSpeed, ok[0] = readLinkSpeed(filepath.Join(device, "current_link_speed"))
	l.capSpeed, ok[1] = readLinkSpeed(filepath.Join(device, "max_link_speed"))
	l.curWidth, ok[2] = readLinkWidth(filepath.Join(device, "current_link_width"))
	l.capWidth, ok[3] = readLinkWidth(filepath.Join(device, "max_link_width"))
	for _, k := range ok {
		if !k {
			return amdLink{state: counterUnknown}
		}
	}
	if resolved != "" {
		up := filepath.Dir(resolved)
		if s, ok := readLinkSpeed(filepath.Join(up, "max_link_speed")); ok && s < l.capSpeed {
			l.capSpeed = s
		}
		if w, ok := readLinkWidth(filepath.Join(up, "max_link_width")); ok && w < l.capWidth {
			l.capWidth = w
		}
	}
	l.state = counterOK
	return l
}

// readLinkSpeed parses "16.0 GT/s PCIe" (or an older "8 GT/s") as GT/s.
// "Unknown" does not parse, which is right: the kernel could not say.
func readLinkSpeed(path string) (float64, bool) {
	s, ok := readSysfsString(path)
	if !ok {
		return 0, false
	}
	f := strings.Fields(s)
	if len(f) < 2 || f[1] != "GT/s" {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return v, err == nil && v > 0
}

func readLinkWidth(path string) (int64, bool) {
	v, ok := readSysfsInt(path)
	return v, ok && v > 0
}

// foldStates reduces one state per card to the node's: every card OK is OK,
// every card unmeasurable is unmeasurable, anything else is unknown. A node
// figure built from a subset of its cards is a wrong figure.
func foldStates(states []counterState) counterState {
	if len(states) == 0 {
		return counterUnknown
	}
	ok, na := 0, 0
	for _, s := range states {
		switch s {
		case counterOK:
			ok++
		case counterUnmeasurable:
			na++
		}
	}
	switch {
	case ok == len(states):
		return counterOK
	case na == len(states):
		return counterUnmeasurable
	}
	return counterUnknown
}

// rasState is one card's RAS state in counterState terms.
func (c amdCardRAS) rasState() counterState {
	switch {
	case !c.hasRAS:
		return counterUnmeasurable
	case c.rasOK:
		return counterOK
	}
	return counterUnknown
}

// emitAMDRAS writes the per-card, per-block evidence and the four gated window
// counters. It emits nothing on a node with no amdgpu card.
func emitAMDRAS(out *emitter, before, after amdRASSample) {
	if len(after.cards) == 0 {
		return
	}
	prev := before.byID()
	sameCards := len(before.cards) == len(after.cards)
	for _, c := range after.cards {
		if _, ok := prev[c.id]; !ok {
			sameCards = false
		}
	}

	emitAMDRASWindow(out, prev, after, sameCards)
	emitAMDBadPages(out, prev, after, sameCards)
	emitAMDLink(out, prev, after)
	emitAMDFirmware(out, after)
}

func emitAMDRASWindow(out *emitter, prev map[string]amdCardRAS, after amdRASSample, sameCards bool) {
	var states []counterState
	for _, c := range after.cards {
		states = append(states, c.rasState())
		if p, ok := prev[c.id]; ok {
			states = append(states, p.rasState())
		}
	}
	switch foldStates(states) {
	case counterUnmeasurable:
		out.set(keyAMDRASUncorrectedWindow, unmeasurableValue)
		out.set(keyAMDRASDeferredWindow, unmeasurableValue)
		return
	case counterUnknown:
		return
	}

	// Lifetime per-card, per-block evidence: every block with a non-zero count.
	var nonzero []string
	var deferredTotal int64
	sawDE := false
	for _, c := range after.cards {
		for _, b := range sortedBlocks(c.blocks) {
			v := c.blocks[b]
			if v.hasDE {
				sawDE = true
				deferredTotal += v.de
			}
			if v.ue != 0 || v.ce != 0 || v.de != 0 {
				nonzero = append(nonzero, fmt.Sprintf("%s/%s ue:%d ce:%d de:%d", c.id, b, v.ue, v.ce, v.de))
			}
		}
	}
	out.set("amd_ras_nonzero_blocks", joinOrNone(nonzero))
	if sawDE {
		out.setInt("amd_ras_deferred", deferredTotal)
	}

	if !sameCards {
		return // a card appeared or vanished mid-window: no honest delta
	}

	// The window: per block, after minus before, clamped at zero by delta().
	var ue, ce, de int64
	deOK, deSeen := true, false
	var rose []string
	for _, c := range after.cards {
		p := prev[c.id]
		if len(p.blocks) != len(c.blocks) {
			return // a block appeared or vanished mid-window
		}
		for _, b := range sortedBlocks(c.blocks) {
			a := c.blocks[b]
			o, ok := p.blocks[b]
			if !ok {
				return
			}
			dUE, _ := delta(o.ue, a.ue, true, true)
			dCE, _ := delta(o.ce, a.ce, true, true)
			ue += dUE
			ce += dCE
			var dDE int64
			if a.hasDE || o.hasDE {
				deSeen = true
				if a.hasDE && o.hasDE {
					dDE, _ = delta(o.de, a.de, true, true)
					de += dDE
				} else {
					deOK = false
				}
			}
			if dUE+dCE+dDE > 0 {
				rose = append(rose, fmt.Sprintf("%s/%s ue+%d ce+%d de+%d", c.id, b, dUE, dCE, dDE))
			}
		}
	}
	out.setInt(keyAMDRASUncorrectedWindow, ue)
	out.setInt("amd_ras_corrected_window", ce)
	switch {
	case !deSeen:
		// No block on any card prints `de`: this kernel or ASIC does not
		// report deferred errors. A declaration, not a zero.
		out.set(keyAMDRASDeferredWindow, unmeasurableValue)
	case deOK:
		out.setInt(keyAMDRASDeferredWindow, de)
	}
	out.set("amd_ras_window_blocks", joinOrNone(rose))
}

func emitAMDBadPages(out *emitter, prev map[string]amdCardRAS, after amdRASSample, sameCards bool) {
	var states []counterState
	var total int64
	for _, c := range after.cards {
		states = append(states, c.badPagesState)
		total += c.badPages
		if p, ok := prev[c.id]; ok {
			states = append(states, p.badPagesState)
		}
	}
	switch foldStates(states) {
	case counterUnmeasurable:
		out.set(keyAMDBadPagesWindow, unmeasurableValue)
		return
	case counterUnknown:
		return
	}
	out.setInt("amd_bad_pages_total", total)
	if !sameCards {
		return
	}
	var d int64
	for _, c := range after.cards {
		n, _ := delta(prev[c.id].badPages, c.badPages, true, true)
		d += n
	}
	out.setInt(keyAMDBadPagesWindow, d)
}

// emitAMDLink counts cards whose link ran below capability at EITHER sample.
func emitAMDLink(out *emitter, prev map[string]amdCardRAS, after amdRASSample) {
	var states []counterState
	var degraded []string
	for _, c := range after.cards {
		states = append(states, c.link.state)
		p, ok := prev[c.id]
		if !ok {
			states = append(states, counterUnknown)
			continue
		}
		states = append(states, p.link.state)
		switch {
		case c.link.degraded():
			degraded = append(degraded, c.id+" "+c.link.String())
		case p.link.degraded():
			degraded = append(degraded, c.id+" "+p.link.String())
		}
	}
	switch foldStates(states) {
	case counterUnmeasurable:
		out.set(keyAMDPCIeLinkDegraded, unmeasurableValue)
	case counterOK:
		out.setInt(keyAMDPCIeLinkDegraded, int64(len(degraded)))
		out.set("amd_pcie_link_degraded_cards", joinOrNone(degraded))
	}
}

// emitAMDFirmware records the vBIOS and per-component firmware versions. Where
// cards disagree, every distinct value is kept, joined by "|", and counted: a
// node whose eight cards run two SMU firmwares is worth knowing about even
// though nothing here gates on it.
func emitAMDFirmware(out *emitter, after amdRASSample) {
	var vbios []string
	fw := map[string][]string{}
	for _, c := range after.cards {
		if c.vbios != "" {
			vbios = appendDistinct(vbios, c.vbios)
		}
		for k, v := range c.fw {
			fw[k] = appendDistinct(fw[k], v)
		}
	}
	if len(vbios) > 0 {
		sort.Strings(vbios)
		out.set("amd_vbios_version", strings.Join(vbios, "|"))
	}
	if len(fw) == 0 {
		return
	}
	names := make([]string, 0, len(fw))
	for k := range fw {
		names = append(names, k)
	}
	sort.Strings(names)
	var parts []string
	var mixed int64
	for _, k := range names {
		vs := fw[k]
		sort.Strings(vs)
		if len(vs) > 1 {
			mixed++
		}
		parts = append(parts, k+":"+strings.Join(vs, "|"))
	}
	out.set("amd_fw_versions", strings.Join(parts, ","))
	out.setInt("amd_fw_mismatched", mixed)
}

func sortedBlocks(m map[string]rasBlockCounts) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func appendDistinct(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

func joinOrNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}
