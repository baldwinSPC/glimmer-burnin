// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// smartPage builds a SMART / Health log page: the critical-warning byte, the
// composite temperature in Kelvin and the media-error counter.
func smartPage(criticalWarning uint8, kelvin uint16, mediaErrors uint64) []byte {
	b := make([]byte, smartLogLen)
	b[0] = criticalWarning
	b[1], b[2] = byte(kelvin), byte(kelvin>>8)
	for i := 0; i < 8; i++ {
		b[160+i] = byte(mediaErrors >> (8 * i))
	}
	return b
}

// fakeDrive is one controller behind the fake ioctl. Its reads are counted,
// so a test can make a counter move between the two ends of the window.
type fakeDrive struct {
	criticalWarning [2]uint8
	kelvin          uint16
	mediaErrors     [2]uint64
	err             error
	reads           int
}

// nvmeFixture adds NVMe controllers to an e2e fixture's sysfs tree and points
// the runner's SMART reader at fakes keyed by device node name.
func nvmeFixture(t *testing.T, f *e2eFixture, drives map[string]*fakeDrive) {
	t.Helper()
	for name := range drives {
		dir := filepath.Join(f.cfg.sysfsRoot, "class", "nvme", name)
		mustWrite(t, filepath.Join(dir, "transport"), "pcie\n")
		mustWrite(t, filepath.Join(dir, "model"), "Fake NVMe\n")
	}
	f.cfg.devRoot = "/fakedev"
	f.cfg.readSmartLog = func(devPath string) ([]byte, error) {
		d, ok := drives[filepath.Base(devPath)]
		if !ok || filepath.Dir(devPath) != "/fakedev" {
			return nil, fmt.Errorf("unexpected device %s", devPath)
		}
		if d.err != nil {
			return nil, d.err
		}
		i := min(d.reads, 1)
		d.reads++
		return smartPage(d.criticalWarning[i], d.kelvin, d.mediaErrors[i]), nil
	}
}

func runCapture(t *testing.T, f *e2eFixture) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	code := run(f.cfg, &buf)
	return code, buf.String()
}

func TestHealthyNVMeIsMeasuredAndPasses(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	d0 := &fakeDrive{kelvin: 314, mediaErrors: [2]uint64{3, 3}}
	d1 := &fakeDrive{kelvin: 320, mediaErrors: [2]uint64{0, 0}}
	nvmeFixture(t, f, map[string]*fakeDrive{"nvme0": d0, "nvme1": d1})

	code, out := runCapture(t, f)
	if code != exitPass {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	for _, want := range []string{
		"nvmeSmartDrives=2",
		"nvmeCriticalWarning=0",
		"nvmeMediaErrorsDelta=0",
		// Lifetime history, evidence only: three old errors do not fail it.
		"nvmeMediaErrors=3",
		// Kelvin converted, hottest controller: 320 K is 47 C.
		"nvmeTempC=47",
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if d0.reads != 2 || d1.reads != 2 {
		t.Errorf("each controller is read at both ends of the window; reads = %d, %d", d0.reads, d1.reads)
	}
}

func TestAMediaErrorDuringTheWindowFailsTheNode(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	nvmeFixture(t, f, map[string]*fakeDrive{
		"nvme0": {kelvin: 314, mediaErrors: [2]uint64{3, 4}},
		"nvme1": {kelvin: 314},
	})
	code, out := runCapture(t, f)
	if code != exitFail {
		t.Fatalf("exit = %d, want %d\n%s", code, exitFail, out)
	}
	if !strings.Contains(out, "HOST_HEALTH_FAULT:") || !strings.Contains(out, "nvmeMediaErrorsDelta=1") {
		t.Errorf("verdict does not name the media error:\n%s", out)
	}
}

func TestACriticalWarningFailsTheNode(t *testing.T) {
	// Raised at the start and cleared by the end still counts: the drive
	// reported it during the test.
	f := newE2EFixture(t, healthyGPU(), "0")
	nvmeFixture(t, f, map[string]*fakeDrive{"nvme0": {criticalWarning: [2]uint8{0x02, 0}, kelvin: 360}})
	code, out := runCapture(t, f)
	if code != exitFail || !strings.Contains(out, "nvmeCriticalWarning=2") {
		t.Fatalf("exit = %d, want %d with nvmeCriticalWarning=2\n%s", code, exitFail, out)
	}
}

func TestAnUnreadableControllerIsOmittedNeverZero(t *testing.T) {
	// One drive answers, the other refuses (no CAP_SYS_ADMIN, or a dead
	// controller). The clean one must not stand for the node.
	f := newE2EFixture(t, healthyGPU(), "0")
	nvmeFixture(t, f, map[string]*fakeDrive{
		"nvme0": {kelvin: 314},
		"nvme1": {err: syscall.EACCES},
	})
	code, out := runCapture(t, f)
	if code != exitPass {
		t.Fatalf("exit = %d, want 0 (an omitted key fails closed upstream, not here)\n%s", code, out)
	}
	if !strings.Contains(out, "nvmeSmartDrives=1\n") {
		t.Errorf("want nvmeSmartDrives=1:\n%s", out)
	}
	for _, k := range []string{keyNVMeCriticalWarning, keyNVMeMediaErrorsDelta, "nvmeMediaErrors"} {
		if strings.Contains(out, "\n"+k+"=") {
			t.Errorf("%s reported although one controller was unread:\n%s", k, out)
		}
	}
	res := runner.Parse("host-health", out, code)
	if _, ok := res.Unmeasurable[keyNVMeCriticalWarning]; ok {
		t.Error("an unread controller was declared n/a; only a node with no NVMe may be")
	}
}

// pciClass writes a PCI function's class file into the fixture.
func pciClass(t *testing.T, f *e2eFixture, slot, class string) {
	t.Helper()
	mustWrite(t, filepath.Join(f.cfg.sysfsRoot, "bus", "pci", "devices", slot, "class"), class+"\n")
}

func TestANodeWithNoNVMeDeclaresNA(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	pciClass(t, f, "0000:01:00.0", "0x030200") // the fixture's GPU
	pciClass(t, f, "0000:02:00.0", "0x020000") // a NIC
	f.cfg.readSmartLog = func(p string) ([]byte, error) {
		t.Errorf("privileged read of %s on a node with no NVMe", p)
		return nil, syscall.EPERM
	}
	code, out := runCapture(t, f)
	if code != exitPass {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	res := runner.Parse("host-health", out, code)
	for _, k := range []string{keyNVMeCriticalWarning, keyNVMeMediaErrorsDelta} {
		if _, ok := res.Unmeasurable[k]; !ok {
			t.Errorf("%s not declared n/a on a node with no NVMe:\n%s", k, out)
		}
		if _, ok := res.Metrics[k]; ok {
			t.Errorf("%s reported as a measurement on a node with no NVMe", k)
		}
	}
}

func TestNVMeAbsenceMustBeEstablished(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, f *e2eFixture){
		// An NVMe function the nvme driver has not bound: a drive is there.
		"unbound NVMe function": func(t *testing.T, f *e2eFixture) {
			pciClass(t, f, "0000:01:00.0", "0x030200")
			pciClass(t, f, "0000:03:00.0", "0x010802")
		},
		// The fixture's GPU has no class file: the scan cannot finish.
		"unreadable PCI class": func(*testing.T, *e2eFixture) {},
		"garbled PCI class": func(t *testing.T, f *e2eFixture) {
			pciClass(t, f, "0000:01:00.0", "display")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newE2EFixture(t, healthyGPU(), "0")
			setup(t, f)
			code, out := runCapture(t, f)
			res := runner.Parse("host-health", out, code)
			for _, k := range []string{keyNVMeCriticalWarning, keyNVMeMediaErrorsDelta} {
				if _, ok := res.Unmeasurable[k]; ok {
					t.Errorf("%s declared n/a without establishing there is no NVMe", k)
				}
				if _, ok := res.Metrics[k]; ok {
					t.Errorf("%s reported with no controller read", k)
				}
			}
		})
	}
	if noNVMeController(filepath.Join(t.TempDir(), "nosys"), filepath.Join(t.TempDir(), "nosys", "class", "nvme")) {
		t.Error("a sysfs with no PCI tree at all was read as a node without NVMe")
	}
}
