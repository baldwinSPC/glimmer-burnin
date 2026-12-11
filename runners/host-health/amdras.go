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
//   - A PCIe link NARROWER than the device's own max_link_width fails the
//     node. A link SLOWER than max_link_speed is evidence only: PCIe power
//     management retrains an idle link to a lower speed, so a passive read of a
//     healthy idle card is routinely below max. Width does not power-manage.
//     Both use the same keys and meaning as the NVIDIA path's
//     pcie_link_width_deficit / pcie_link_gen_deficit: max minus current,
//     worst card, read at the close of the window.
//   - A card whose retired-page count has reached the bad-page (RMA)
//     threshold fails the node, when a threshold is configured; see
//     badPageThreshold.
//   - An interface the driver does not expose on ANY card is declared `n/a`,
//     never a pass and never a zero. An interface present but unreadable, or
//     present on some cards and not others, is OMITTED, so a gate on it fails
//     closed.

// Runner-side keys this file gates on. pkg/runner normalises them to
// amdRasUncorrectedWindow, amdRasDeferredWindow, amdBadPagesWindow,
// amdBadPagesOverThreshold and pcieLinkWidthDeficit, all registered Acceptance
// in pkg/contract. keyPCIeLinkGenDeficit is emitted but is evidence.
const (
	keyAMDRASUncorrectedWindow  = "amd_ras_uncorrected_window"
	keyAMDRASDeferredWindow     = "amd_ras_deferred_window"
	keyAMDBadPagesWindow        = "amd_bad_pages_window"
	keyAMDBadPagesOverThreshold = "amd_bad_pages_over_threshold"
	keyPCIeLinkWidthDeficit     = "pcie_link_width_deficit"
	keyPCIeLinkGenDeficit       = "pcie_link_gen_deficit"
)

// rasBlockCounts is one block's counters. de is valid only when hasDE: the
// kernel prints it for UMC alone, and its absence elsewhere is not a zero.
type rasBlockCounts struct {
	ue, ce, de int64
	hasDE      bool
}

// amdLink is one card's PCIe link as sysfs reports it, width and speed read
// independently so an "Unknown" speed does not take the width gate with it.
type amdLink struct {
	widthState, speedState counterState
	curWidth, maxWidth     int64
	curSpeed, maxSpeed     float64 // GT/s
}

// widthDeficit and speedDeficit are max minus current, clamped at zero.
func (l amdLink) widthDeficit() int64 {
	if d := l.maxWidth - l.curWidth; d > 0 {
		return d
	}
	return 0
}

func (l amdLink) speedDeficit() float64 {
	if d := l.maxSpeed - l.curSpeed; d > 0 {
		return d
	}
	return 0
}

func (l amdLink) belowMax() string {
	var parts []string
	if l.widthState == counterOK && l.widthDeficit() > 0 {
		parts = append(parts, fmt.Sprintf("x%d<x%d", l.curWidth, l.maxWidth))
	}
	if l.speedState == counterOK && l.speedDeficit() > 0 {
		parts = append(parts, fmt.Sprintf("%gGT/s<%gGT/s", l.curSpeed, l.maxSpeed))
	}
	return strings.Join(parts, " ")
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

	// vramBytes is mem_info_vram_total, for the formula threshold.
	vramBytes int64
	vramOK    bool

	vbios string
	fw    map[string]string
}

// amdRASSample is every amdgpu card on the node, sorted by id, and the
// bad-page threshold in force.
type amdRASSample struct {
	cards     []amdCardRAS
	threshold badPageThreshold
}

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
	s.threshold = resolveBadPageThreshold(os.Getenv(envBadPageThreshold),
		filepath.Join(sysfsRoot, "module", "amdgpu", "parameters", "bad_page_threshold"))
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

	c.link = readAMDLink(device)
	c.vramBytes, c.vramOK = readSysfsInt(filepath.Join(device, "mem_info_vram_total"))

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

// readAMDLink reads the card's current link width and speed against the
// device's own maximum. Each pair is n/a when neither file exists and unknown
// when one is missing or does not parse.
func readAMDLink(device string) amdLink {
	var l amdLink
	l.widthState = linkPairState(device, "current_link_width", "max_link_width", func(cur, max string) bool {
		var ok1, ok2 bool
		l.curWidth, ok1 = readLinkWidth(cur)
		l.maxWidth, ok2 = readLinkWidth(max)
		return ok1 && ok2
	})
	l.speedState = linkPairState(device, "current_link_speed", "max_link_speed", func(cur, max string) bool {
		var ok1, ok2 bool
		l.curSpeed, ok1 = readLinkSpeed(cur)
		l.maxSpeed, ok2 = readLinkSpeed(max)
		return ok1 && ok2
	})
	return l
}

func linkPairState(device, curName, maxName string, read func(cur, max string) bool) counterState {
	cur, max := filepath.Join(device, curName), filepath.Join(device, maxName)
	_, errC := os.Stat(cur)
	_, errM := os.Stat(max)
	if os.IsNotExist(errC) && os.IsNotExist(errM) {
		return counterUnmeasurable
	}
	if !read(cur, max) {
		return counterUnknown
	}
	return counterOK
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

// emitAMDRAS writes the per-card, per-block evidence and the gated window, threshold
// and link counters. It emits nothing on a node with no amdgpu card.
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
	emitAMDLink(out, after)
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
		out.set(keyAMDBadPagesOverThreshold, unmeasurableValue)
		return
	case counterUnknown:
		return
	}
	out.setInt("amd_bad_pages_total", total)
	emitBadPageThreshold(out, after)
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

// envBadPageThreshold overrides the bad-page (RMA) threshold: a positive
// integer is pages per card, "formula" is the driver's own formula below, and
// "none" turns the gate off (declared n/a). Unset, the runner uses whatever the
// amdgpu module itself was told, where sysfs lets it be computed.
const envBadPageThreshold = "BURNIN_AMD_BAD_PAGE_THRESHOLD"

// rasBadPageCover is the driver's "typical ECC bad page rate is 1 bad page per
// 100MB VRAM" (RAS_BAD_PAGE_COVER in amdgpu_ras.c), which it uses as the
// threshold when the amdgpu.bad_page_threshold module parameter is -2.
const rasBadPageCover = 100 * 1024 * 1024

// badPageThreshold is the retired-page count at which a card is treated as due
// for RMA. amdgpu_ras_validate_threshold (amdgpu_ras.c) documents the module
// parameter: -1 (the default) derives the threshold from reserved memory the
// driver does not expose in sysfs and only warns; 0 disables retirement; -2 is
// 1 page per 100 MiB of VRAM; a positive value is a user threshold at which the
// driver halts. Only -2 and a positive value can be reproduced from sysfs, so
// those are the only defaults taken; otherwise there is no threshold and the
// gate is declared n/a rather than invented.
type badPageThreshold struct {
	source  string // env, module-param, or "" (none configured)
	fixed   int64  // pages per card, when > 0
	formula bool   // pages per card = VRAM / 100 MiB
	invalid string // an env value this runner could not parse
}

func resolveBadPageThreshold(env, moduleParam string) badPageThreshold {
	switch v := strings.TrimSpace(env); {
	case v == "":
	case strings.EqualFold(v, "none"):
		return badPageThreshold{}
	case strings.EqualFold(v, "formula"):
		return badPageThreshold{source: "env", formula: true}
	default:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return badPageThreshold{source: "env", invalid: v}
		}
		return badPageThreshold{source: "env", fixed: n}
	}
	n, ok := readSysfsInt(moduleParam)
	switch {
	case !ok:
		return badPageThreshold{}
	case n > 0:
		return badPageThreshold{source: "module-param", fixed: n}
	case n == -2:
		return badPageThreshold{source: "module-param", formula: true}
	}
	return badPageThreshold{}
}

// forCard is the threshold for one card, false when it cannot be computed.
func (t badPageThreshold) forCard(c amdCardRAS) (int64, bool) {
	if t.fixed > 0 {
		return t.fixed, true
	}
	if !c.vramOK || c.vramBytes < rasBadPageCover {
		return 0, false
	}
	return c.vramBytes / rasBadPageCover, true
}

// emitBadPageThreshold counts cards whose retired-page count has REACHED the
// threshold (amdgpu_ras_validate_threshold's wording: "when threshold is
// reached"). Called only when every card's bad-page list was read.
func emitBadPageThreshold(out *emitter, after amdRASSample) {
	t := after.threshold
	switch {
	case t.invalid != "":
		out.set("amd_bad_page_threshold_source", "invalid "+envBadPageThreshold+" "+t.invalid)
		return // omitted: a misconfigured gate fails closed, never passes
	case t.source == "":
		out.set(keyAMDBadPagesOverThreshold, unmeasurableValue)
		out.set("amd_bad_page_threshold_source", "none")
		return
	}
	src := t.source
	if t.formula {
		src += " formula"
	}
	out.set("amd_bad_page_threshold_source", src)
	var over, lowest int64
	for i, c := range after.cards {
		limit, ok := t.forCard(c)
		if !ok {
			return
		}
		if i == 0 || limit < lowest {
			lowest = limit
		}
		if c.badPages >= limit {
			over++
		}
	}
	out.setInt("amd_bad_page_threshold", lowest)
	out.setInt(keyAMDBadPagesOverThreshold, over)
}

// emitAMDLink writes the width and speed deficits under the NVIDIA path's
// names and meaning: max minus current, worst card, at the close of the
// window. A key another probe already set is left alone, so one node never
// gets two readings of the same name.
func emitAMDLink(out *emitter, after amdRASSample) {
	var ws, ss []counterState
	var width int64
	var speed float64
	var below []string
	for _, c := range after.cards {
		ws = append(ws, c.link.widthState)
		ss = append(ss, c.link.speedState)
		if c.link.widthState == counterOK && c.link.widthDeficit() > width {
			width = c.link.widthDeficit()
		}
		if c.link.speedState == counterOK && c.link.speedDeficit() > speed {
			speed = c.link.speedDeficit()
		}
		if b := c.link.belowMax(); b != "" {
			below = append(below, c.id+" "+b)
		}
	}
	setLink := func(key, value string, st counterState) {
		if _, taken := out.get(key); taken {
			return
		}
		switch st {
		case counterOK:
			out.set(key, value)
		case counterUnmeasurable:
			out.set(key, unmeasurableValue)
		}
	}
	wst, sst := foldStates(ws), foldStates(ss)
	setLink(keyPCIeLinkWidthDeficit, strconv.FormatInt(width, 10), wst)
	setLink(keyPCIeLinkGenDeficit, strconv.FormatFloat(speed, 'f', -1, 64), sst)
	if wst == counterOK || sst == counterOK {
		out.set("amd_pcie_link_below_max", joinOrNone(below))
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
