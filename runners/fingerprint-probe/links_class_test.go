// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeLink is one end of a PCIe link as sysfs shows it. An empty field is a
// file that does not exist.
type fakeLink struct{ curW, maxW, curS, maxS string }

func gen(n int) string {
	return map[int]string{1: "2.5 GT/s PCIe", 3: "8.0 GT/s PCIe", 4: "16.0 GT/s PCIe", 5: "32.0 GT/s PCIe"}[n]
}

// fakePCI builds a sysfs tree under a temp dir: devices/pci0000:00 holding
// each device, either behind its own root port (port != nil) or on the root
// bus, and bus/pci/devices symlinks to each, as the kernel lays them out.
type fakePCI struct {
	t    *testing.T
	sys  string
	next int
}

func newFakePCI(t *testing.T) *fakePCI {
	t.Helper()
	sys := filepath.Join(t.TempDir(), "sys")
	for _, d := range []string{"devices/pci0000:00", "bus/pci/devices"} {
		if err := os.MkdirAll(filepath.Join(sys, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return &fakePCI{t: t, sys: sys}
}

func (f *fakePCI) write(dir, name, val string) {
	f.t.Helper()
	if val == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(val+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakePCI) node(parent, bdf, class string, l fakeLink) string {
	f.t.Helper()
	dir := filepath.Join(parent, bdf)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		f.t.Fatal(err)
	}
	f.write(dir, "class", class)
	f.write(dir, "current_link_width", l.curW)
	f.write(dir, "max_link_width", l.maxW)
	f.write(dir, "current_link_speed", l.curS)
	f.write(dir, "max_link_speed", l.maxS)
	if err := os.Symlink(dir, filepath.Join(f.sys, "bus", "pci", "devices", bdf)); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// add places a device behind a new root port whose link is port, or on the
// root bus when port is nil, and returns the device's BDF.
func (f *fakePCI) add(class string, dev fakeLink, port *fakeLink) string {
	f.t.Helper()
	f.next++
	root := filepath.Join(f.sys, "devices", "pci0000:00")
	bdf := fmt.Sprintf("0000:%02x:00.0", f.next)
	parent := root
	if port != nil {
		parent = f.node(root, fmt.Sprintf("0000:00:%02x.0", f.next), "0x060400", *port)
	}
	f.node(parent, bdf, class, dev)
	return bdf
}

func (f *fakePCI) read() map[string]string {
	got := map[string]string{}
	for _, m := range pcieLinks(f.sys, linkConfig{}) {
		got[m.key] = m.val
	}
	return got
}

func link(w, s int) fakeLink {
	return fakeLink{curW: strconv.Itoa(w), maxW: strconv.Itoa(w), curS: gen(s), maxS: gen(s)}
}

var testClasses = []struct {
	name, class, degradedKey, unknownKey string
}{
	{"gpu", "0x030200", "pcieGpuLinksDegraded", "pcieGpuLinksUnknown"},
	{"accelerator", "0x120000", "pcieGpuLinksDegraded", "pcieGpuLinksUnknown"},
	{"nic", "0x020000", "pcieNicLinksDegraded", "pcieNicLinksUnknown"},
	{"nvme", "0x010802", "pcieNvmeLinksDegraded", "pcieNvmeLinksUnknown"},
	{"other", "0x010700", "pcieOtherLinksDegraded", "pcieOtherLinksUnknown"},
}

// Every class, every case: a link below what device and slot allow is
// degraded, a link held down only by its slot is not, and a link that cannot
// be read is counted unknown and never passes as zero.
func TestEveryClassCountsDegradedSlotLimitedAndUnreadableLinks(t *testing.T) {
	gen5x16 := link(16, 5)
	cases := []struct {
		name               string
		dev                fakeLink
		port               *fakeLink
		degraded, unknown  string
		detail, unknownWhy string
	}{
		{name: "trained narrow in a full slot",
			dev:  fakeLink{curW: "8", maxW: "16", curS: gen(5), maxS: gen(5)},
			port: &gen5x16, degraded: "1", unknown: "0", detail: "x8/x16 32/32 GT/s"},
		{name: "trained slow in a full slot",
			dev:  fakeLink{curW: "16", maxW: "16", curS: gen(3), maxS: gen(5)},
			port: &gen5x16, degraded: "1", unknown: "0", detail: "x16/x16 8/32 GT/s"},
		{name: "slot-limited: Gen5 x16 card at Gen4 x8 in a Gen4 x8 slot",
			dev:  fakeLink{curW: "8", maxW: "16", curS: gen(4), maxS: gen(5)},
			port: &fakeLink{curW: "8", maxW: "8", curS: gen(4), maxS: gen(4)}, degraded: "0", unknown: "0"},
		{name: "below even the slot: x4 in an x8 slot",
			dev:  fakeLink{curW: "4", maxW: "16", curS: gen(4), maxS: gen(5)},
			port: &fakeLink{curW: "4", maxW: "8", curS: gen(4), maxS: gen(4)}, degraded: "1", unknown: "0",
			detail: "x4/x8 16/16 GT/s"},
		{name: "on a root bus, healthy against its own cap",
			dev: gen5x16, degraded: "0", unknown: "0"},
		{name: "current speed unreadable",
			dev:  fakeLink{curW: "16", maxW: "16", curS: "Unknown", maxS: gen(5)},
			port: &gen5x16, degraded: "0", unknown: "1", unknownWhy: "unreadable current speed"},
		{name: "current width reads 0",
			dev:  fakeLink{curW: "0", maxW: "16", curS: gen(5), maxS: gen(5)},
			port: &gen5x16, degraded: "0", unknown: "1", unknownWhy: "unreadable current width"},
		{name: "slot cap unreadable",
			dev:  gen5x16,
			port: &fakeLink{curW: "16", maxW: "16", curS: gen(5)}, degraded: "0", unknown: "1",
			unknownWhy: "max speed"},
		{name: "one link file missing",
			dev:  fakeLink{curW: "16", maxW: "16", curS: gen(5)},
			port: &gen5x16, degraded: "0", unknown: "1", unknownWhy: "unreadable max speed"},
	}
	for _, cl := range testClasses {
		for _, tc := range cases {
			t.Run(cl.name+"/"+tc.name, func(t *testing.T) {
				f := newFakePCI(t)
				bdf := f.add(cl.class, tc.dev, tc.port)
				got := f.read()
				if got[cl.degradedKey] != tc.degraded || got[cl.unknownKey] != tc.unknown {
					t.Fatalf("%s = %q, %s = %q; want %s and %s", cl.degradedKey, got[cl.degradedKey],
						cl.unknownKey, got[cl.unknownKey], tc.degraded, tc.unknown)
				}
				if got["pcieLinksDegraded"] != tc.degraded || got["pcieLinksUnknown"] != tc.unknown {
					t.Errorf("totals %q/%q, want %s/%s", got["pcieLinksDegraded"], got["pcieLinksUnknown"],
						tc.degraded, tc.unknown)
				}
				// Every other class reads a measured zero, never n/a.
				for _, other := range testClasses {
					if other.degradedKey == cl.degradedKey {
						continue
					}
					if got[other.degradedKey] != "0" || got[other.unknownKey] != "0" {
						t.Errorf("%s = %q, %s = %q on a node with none", other.degradedKey,
							got[other.degradedKey], other.unknownKey, got[other.unknownKey])
					}
				}
				label := map[string]string{"accelerator": "gpu"}[cl.name]
				if label == "" {
					label = cl.name
				}
				if tc.detail != "" {
					if want := bdf + " " + label + " " + tc.detail; !strings.Contains(got["pcieLinkDetail"], want) {
						t.Errorf("pcieLinkDetail = %q, want %q", got["pcieLinkDetail"], want)
					}
				} else if d, ok := got["pcieLinkDetail"]; ok {
					t.Errorf("pcieLinkDetail = %q with nothing degraded", d)
				}
				if tc.unknownWhy != "" {
					if d := got["pcieLinkUnknownDetail"]; !strings.Contains(d, bdf+" "+label) || !strings.Contains(d, tc.unknownWhy) {
						t.Errorf("pcieLinkUnknownDetail = %q, want %s %s ... %s", d, bdf, label, tc.unknownWhy)
					}
				}
			})
		}
	}
}

// The three cases with no link to judge are each established by the kernel,
// and each is checked against the case that looks like it and is not.
func TestOnlyAPositivelyEstablishedAbsenceOfALinkIsNotCounted(t *testing.T) {
	gen5x16 := link(16, 5)
	t.Run("a virtual function shares its physical function's link", func(t *testing.T) {
		f := newFakePCI(t)
		bdf := f.add("0x020000", fakeLink{curW: "0", maxW: "0", curS: "Unknown", maxS: "Unknown"}, &gen5x16)
		pf := f.add("0x020000", gen5x16, &gen5x16)
		dev, _ := filepath.EvalSymlinks(filepath.Join(f.sys, "bus", "pci", "devices", bdf))
		if err := os.Symlink(filepath.Join(f.sys, "bus", "pci", "devices", pf), filepath.Join(dev, "physfn")); err != nil {
			t.Fatal(err)
		}
		expect(t, f.read(), map[string]string{"pcieNicLinksDegraded": "0", "pcieNicLinksUnknown": "0"})
	})
	t.Run("a conventional-PCI display adapter has no link files", func(t *testing.T) {
		f := newFakePCI(t)
		f.add("0x030000", fakeLink{}, &gen5x16)
		expect(t, f.read(), map[string]string{"pcieGpuLinksDegraded": "0", "pcieGpuLinksUnknown": "0"})
	})
	for _, c := range []struct{ class, key string }{
		{"0x030200", "pcieGpuLinksUnknown"}, {"0x120000", "pcieGpuLinksUnknown"},
		{"0x020000", "pcieNicLinksUnknown"}, {"0x010802", "pcieNvmeLinksUnknown"},
	} {
		t.Run("a "+c.class+" PCI Express part with no link files is unknown", func(t *testing.T) {
			f := newFakePCI(t)
			f.add(c.class, fakeLink{}, &gen5x16)
			expect(t, f.read(), map[string]string{c.key: "1"})
		})
	}
	t.Run("an integrated endpoint on the root bus advertises no link", func(t *testing.T) {
		f := newFakePCI(t)
		f.add("0x088000", fakeLink{curW: "0", maxW: "0", curS: "Unknown", maxS: "Unknown"}, nil)
		expect(t, f.read(), map[string]string{"pcieOtherLinksDegraded": "0", "pcieOtherLinksUnknown": "0"})
	})
	t.Run("the same zero capability behind a port is unknown", func(t *testing.T) {
		f := newFakePCI(t)
		f.add("0x088000", fakeLink{curW: "0", maxW: "0", curS: "Unknown", maxS: "Unknown"}, &gen5x16)
		expect(t, f.read(), map[string]string{"pcieOtherLinksUnknown": "1"})
	})
	t.Run("bridges and ports are the slot, not counted devices", func(t *testing.T) {
		f := newFakePCI(t)
		// An empty root port: link down, nothing behind it.
		f.add("0x060400", fakeLink{curW: "0", maxW: "16", curS: "Unknown", maxS: gen(5)}, nil)
		expect(t, f.read(), map[string]string{"pcieOtherLinksUnknown": "0", "pcieLinksUnknown": "0"})
	})
}

// A positive count is a fact even beside an unreadable device, and the
// unknown count is reported alongside it rather than hiding it.
func TestDegradedAndUnknownAreCountedSeparately(t *testing.T) {
	gen5x16 := link(16, 5)
	f := newFakePCI(t)
	f.add("0x030200", fakeLink{curW: "8", maxW: "16", curS: gen(5), maxS: gen(5)}, &gen5x16)
	f.add("0x030200", fakeLink{curW: "16", maxW: "16", curS: "Unknown", maxS: gen(5)}, &gen5x16)
	f.add("0x030200", gen5x16, &gen5x16)
	expect(t, f.read(), map[string]string{
		"pcieGpuLinksDegraded": "1", "pcieGpuLinksUnknown": "1", "pcieLinksDegraded": "1", "pcieLinksUnknown": "1",
	})
}
