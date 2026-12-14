// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build unix

package nodetelemetry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
}

// A fake /dev/kmsg (a regular file): what was there before the first sample
// never counts, and each sample's counts are running totals.
func TestMachineChecksCountFromTheTail(t *testing.T) {
	root := t.TempDir()
	env := Env{SysfsRoot: filepath.Join(root, "sys"), DevRoot: filepath.Join(root, "dev")}
	writeFile(t, filepath.Join(root, "sys/devices/system/machinecheck/machinecheck0/check_interval"), "300\n")
	kmsg := filepath.Join(root, "dev/kmsg")
	writeFile(t, kmsg, "0,1,1,-;mce: [Hardware Error]: CPU 0: Machine Check Exception: 5 Bank 4: b200000000070f0f\n")

	c := &mceCollector{arch: "amd64", open: openKmsg}
	s := NewSample()
	c.Collect(context.Background(), env, s)
	if s.Values["mce.correctedErrors"] != 0 || s.Values["mce.uncorrectedErrors"] != 0 || len(s.Unreadable) != 0 {
		t.Fatalf("first sample %v %v: history before the sampler started must not count", s.Values, s.Unreadable)
	}

	appendFile(t, kmsg, strings.Join([]string{
		"4,2,2,-;mce: [Hardware Error]: Machine check events logged",
		"3,3,3,-;mce: [Hardware Error]: CPU 3: Machine Check: 0 Bank 5: 9c00000000800400",
		" SUBSYSTEM=machinecheck",
		"3,4,4,-;{1}[Hardware Error]: event severity: corrected",
		"3,5,5,-;{2}[Hardware Error]: event severity: info",
		"0,6,6,-;mce: [Hardware Error]: CPU 7: Machine Check: 0 Bank 4: bd80000000100134",
		"6,7,7,-;NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus",
		"",
	}, "\n"))
	s = NewSample()
	c.Collect(context.Background(), env, s)
	if s.Values["mce.correctedErrors"] != 3 || s.Values["mce.uncorrectedErrors"] != 1 {
		t.Fatalf("second sample %v, want 3 corrected and 1 uncorrected", s.Values)
	}
	s = NewSample()
	c.Collect(context.Background(), env, s)
	if s.Values["mce.correctedErrors"] != 3 || s.Values["mce.uncorrectedErrors"] != 1 {
		t.Fatalf("a quiet interval must keep the running totals, got %v", s.Values)
	}
}

func TestMachineChecksUnreadableNeverZero(t *testing.T) {
	root := t.TempDir()
	env := Env{SysfsRoot: filepath.Join(root, "sys"), DevRoot: filepath.Join(root, "dev")}
	check := func(name string, c *mceCollector, want string) {
		t.Helper()
		s := NewSample()
		c.Collect(context.Background(), env, s)
		if len(s.Values) != 0 {
			t.Errorf("%s: values %v, want none", name, s.Values)
		}
		r := s.Unreadable["mce.uncorrectedErrors"]
		if r == "" {
			r = s.NotApplicable["mce.uncorrectedErrors"]
		}
		if !strings.Contains(r, want) {
			t.Errorf("%s: reason %q, want it to mention %q", name, r, want)
		}
	}
	// No reporting path: a quiet log proves nothing.
	check("x86 without machinecheck", &mceCollector{arch: "amd64", open: openKmsg}, "machinecheck")
	check("arm64 without HEST", &mceCollector{arch: "arm64", open: openKmsg}, "HEST")
	check("riscv", &mceCollector{arch: "riscv64", open: openKmsg}, "riscv64")

	// Reporting path present, no /dev/kmsg mounted.
	writeFile(t, filepath.Join(root, "sys/firmware/acpi/tables/HEST"), "HEST")
	check("no kmsg", &mceCollector{arch: "arm64", open: openKmsg}, "kmsg")

	// Records dropped: unreadable from then on, not a floor passed off as a count.
	c := &mceCollector{arch: "arm64", open: func(string) (kmsgReader, error) { return &fakeKmsg{dropped: true}, nil }}
	check("dropped", c, "dropped")
	check("dropped, next sample", c, "dropped")
	c = &mceCollector{arch: "arm64", open: func(string) (kmsgReader, error) { return &fakeKmsg{err: errors.New("EIO")}, nil }}
	check("read error", c, "EIO")
}

type fakeKmsg struct {
	dropped bool
	err     error
}

func (f *fakeKmsg) Drain(func(string)) (bool, error) { return f.dropped, f.err }
func (f *fakeKmsg) Close() error                     { return nil }

func TestGracePowerMeters(t *testing.T) {
	root := t.TempDir()
	env := Env{SysfsRoot: filepath.Join(root, "sys")}
	for i, m := range []struct{ label, uw string }{
		{"Module Power Socket 0", "500000000"},
		{"Grace Power Socket 0", "250000000"},
		{"CPU Power Socket 0", "200000000"},
		{"Grace Power Socket 1", ""},
		{"Grace Power Socket 2", "230000000"},
	} {
		d := filepath.Join(root, "sys/class/hwmon", "hwmon"+string(rune('0'+i)), "device")
		writeFile(t, filepath.Join(d, "power1_oem_info"), m.label+"\n")
		// acpi_power_meter exposes power1_average and no power1_input; socket 2
		// has only power1_input, the fallback.
		attr := "power1_average"
		if m.label == "Grace Power Socket 2" {
			attr = "power1_input"
		}
		writeFile(t, filepath.Join(d, attr), m.uw+"\n")
	}
	s := NewSample()
	powerMeterCollector{}.Collect(context.Background(), env, s)
	if got := s.Values["powermeter.gracePowerW[package=0]"]; got != 250 {
		t.Errorf("socket 0 = %v W, want 250 (the Grace rail only)", got)
	}
	if got := s.Values["powermeter.gracePowerW[package=2]"]; got != 230 {
		t.Errorf("socket 2 = %v W, want 230 (power1_input fallback)", got)
	}
	if _, ok := s.Values["powermeter.gracePowerW[package=1]"]; ok {
		t.Error("an unreadable meter must not read as a value")
	}
	if s.Unreadable["powermeter.gracePowerW[package=1]"] == "" {
		t.Error("an unreadable meter must say why")
	}

	s = NewSample()
	powerMeterCollector{}.Collect(context.Background(), Env{SysfsRoot: t.TempDir()}, s)
	if len(s.Values) != 0 || !strings.Contains(s.NotApplicable["powermeter.gracePowerW"], "not a Grace node") {
		t.Errorf("no meter: %v %v", s.Values, s.NotApplicable)
	}
}
