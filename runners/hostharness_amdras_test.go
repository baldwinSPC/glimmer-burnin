// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An amdgpu sysfs tree for the -rocm rows of the host harness
// (hostharness_test.go): what BURNIN_SYSFS_ROOT points at in place of /sys.
// One card per stand-in device, each a real PCI function under a root port:
//
//	sys/devices/pci0000:00/0000:00:01.0/<bdf>/   link speed and width, AER
//	    driver -> .../drivers/amdgpu                totals, ras/<block>_err_count,
//	    ras/                                        ras/gpu_vram_bad_pages
//	sys/bus/pci/devices/<bdf>   -> the function
//	sys/class/drm/cardN/device  -> the function
//
// Every counter reads zero: a healthy board. A case changes one file (before
// the run, or mid-window with amdSysfsWriteAfter) to inject its fault.

const amdPort = "0000:00:01.0"

// amdSysfsDevice is the directory of the stand-in function at bdf.
func amdSysfsDevice(c *caseDirs, bdf string) string {
	return filepath.Join(c.dir, "sys", "devices", "pci0000:00", amdPort, bdf)
}

// amdSysfs writes the tree for the given PCI addresses into {dir}/sys.
func amdSysfsTree(buses ...string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		t.Helper()
		root := filepath.Join(c.dir, "sys")
		port := filepath.Join(root, "devices", "pci0000:00", amdPort)
		link := func(dir string) {
			c.file(t, amdRel(c, filepath.Join(dir, "current_link_speed")), "32.0 GT/s PCIe\n")
			c.file(t, amdRel(c, filepath.Join(dir, "max_link_speed")), "32.0 GT/s PCIe\n")
			c.file(t, amdRel(c, filepath.Join(dir, "current_link_width")), "16\n")
			c.file(t, amdRel(c, filepath.Join(dir, "max_link_width")), "16\n")
			c.file(t, amdRel(c, filepath.Join(dir, "aer_dev_correctable")), "RxErr 0\nTOTAL_ERR_COR 0\n")
			c.file(t, amdRel(c, filepath.Join(dir, "aer_dev_nonfatal")), "Undefined 0\nTOTAL_ERR_NONFATAL 0\n")
			c.file(t, amdRel(c, filepath.Join(dir, "aer_dev_fatal")), "Undefined 0\nTOTAL_ERR_FATAL 0\n")
		}
		link(port)
		drivers := c.mkdir(t, "sys/bus/pci/drivers/amdgpu")
		for i, bdf := range buses {
			dev := filepath.Join(port, bdf)
			link(dev)
			for _, block := range []string{"umc", "gfx", "xgmi_wafl", "pcie_bif"} {
				c.file(t, amdRel(c, filepath.Join(dev, "ras", block+"_err_count")), "ue: 0\nce: 0\n")
			}
			c.file(t, amdRel(c, filepath.Join(dev, "ras", "gpu_vram_bad_pages")), "")
			amdSymlink(t, drivers, filepath.Join(dev, "driver"))
			c.mkdir(t, "sys/bus/pci/devices")
			amdSymlink(t, dev, filepath.Join(root, "bus", "pci", "devices", bdf))
			card := c.mkdir(t, "sys/class/drm/card"+string(rune('0'+i)))
			amdSymlink(t, dev, filepath.Join(card, "device"))
		}
	}
}

// amdSetups runs several setups in order.
func amdSetups(fs ...func(*testing.T, *caseDirs)) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		for _, f := range fs {
			f(t, c)
		}
	}
}

// amdSysfsFile overwrites one file of the device at bdf before the run, or,
// with body "", removes it (an attribute the kernel no longer exposes reads as
// absent; one it cannot read is a different fault — see amdSysfsUnreadable).
func amdSysfsFile(bdf, name, body string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		p := filepath.Join(amdSysfsDevice(c, bdf), name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// amdSysfsUnreadable makes one file of the device at bdf answer what amdgpu
// answers for a RAS query it cannot serve: "Query currently inaccessible".
// Neither a count nor a list; the reader must treat it as unread.
func amdSysfsUnreadable(bdf, name string) func(*testing.T, *caseDirs) {
	return amdSysfsFile(bdf, name, "Query currently inaccessible\n")
}

// amdSysfsWriteAfter rewrites one file of the device at bdf once the runner
// has issued n copies (afterCopies): a counter that moves while the load runs,
// after the runner's baseline rather than a sleep from process start that a
// loaded host can outrun. A runner that reads a baseline under its first copy
// needs n = 2, one that reads it before any copy n = 1.
func amdSysfsWriteAfter(n int, bdf, name, body string) func(*caseDirs, *os.Process) {
	return afterCopies(n, 30*time.Second, func(c *caseDirs) {
		p := filepath.Join(amdSysfsDevice(c, bdf), name)
		tmp := p + ".tmp"
		if os.WriteFile(tmp, []byte(body), 0o600) == nil {
			_ = os.Rename(tmp, p)
		}
	})
}

func amdRel(c *caseDirs, abs string) string {
	r, err := filepath.Rel(c.dir, abs)
	if err != nil {
		panic(err)
	}
	return r
}

func amdSymlink(t *testing.T, target, at string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, at); err != nil {
		t.Fatal(err)
	}
}

// amdFatalKmsgAfter appends, once the runner has issued its first copy, the record amdgpu logs when a
// ring times out on the device at bdf: a fatal kernel-log event on a device
// under test (kmsg/kernsig_table.h), which fails the run. A case whose own
// fault is one the runner deliberately leaves to a gate (an unread counter is
// omitted, not failed) carries it as well, so the run cannot settle Pass.
func amdFatalKmsgAfter(bdf string) func(*caseDirs, *os.Process) {
	return afterCopies(1, 30*time.Second, func(c *caseDirs) {
		appendLine(filepath.Join(c.dir, "kmsg"),
			"3,900,9000000,-;amdgpu "+bdf+": amdgpu: ring gfx_0.0.0 timeout, signaled seq=10, emitted seq=12")
	})
}

// amdDuring runs several mid-window actions side by side.
func amdDuring(fs ...func(*caseDirs, *os.Process)) func(*caseDirs, *os.Process) {
	return func(c *caseDirs, p *os.Process) {
		done := make(chan struct{}, len(fs))
		for _, f := range fs {
			go func() { f(c, p); done <- struct{}{} }()
		}
		for range fs {
			<-done
		}
	}
}
