// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// fakePCI writes a sysfs PCI tree with the given vendor per address.
func fakePCI(t *testing.T, devs map[string]string) Env {
	t.Helper()
	root := t.TempDir()
	for addr, vendor := range devs {
		d := filepath.Join(root, "bus", "pci", "devices", addr)
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		for name, v := range map[string]string{"class": "0x030200\n", "vendor": vendor + "\n"} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return Env{SysfsRoot: root}
}

// collectSettled collects until the background read has landed.
func collectSettled(t *testing.T, c *nvidiaMemCollector, env Env) *Sample {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := NewSample()
		c.Collect(context.Background(), env, s)
		c.mu.Lock()
		done := c.have && !c.inflight
		c.mu.Unlock()
		if done {
			s = NewSample()
			c.Collect(context.Background(), env, s)
			return s
		}
		if time.Now().After(deadline) {
			t.Fatal("the nvidia-smi read never landed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fixed(out string, err error) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return []byte(out), err }
}

func TestNvidiaMemReadsEveryDevice(t *testing.T) {
	env := fakePCI(t, map[string]string{"0000:01:00.0": "0x10de", "0000:41:00.0": "0x10de", "0000:c1:00.0": "0x1002"})
	c := &nvidiaMemCollector{now: time.Now, query: fixed(
		"00000000:01:00.0, Enabled, 3, 0, No, No, 5, 5, 16, 16\n"+
			"00000000:41:00.0, Enabled, 0, 1, Yes, No, 4, 5, 8, 16\n", nil)}
	s := collectSettled(t, c, env)

	want := map[string]float64{
		Key("nvidiamem.eccCorrected", "0000:01:00.0"):     3,
		Key("nvidiamem.eccUncorrected", "0000:41:00.0"):   1,
		Key("nvidiamem.remapPending", "0000:41:00.0"):     1,
		Key("nvidiamem.remapFailure", "0000:01:00.0"):     0,
		Key("nvidiamem.pcieLinkGen", "0000:41:00.0"):      4,
		Key("nvidiamem.pcieLinkWidthMax", "0000:41:00.0"): 16,
	}
	for k, v := range want {
		if got, ok := s.Values[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v; unreadable: %q", k, got, ok, v, s.Unreadable[k])
		}
	}
	for k := range s.Values {
		if FieldOf(k) != "" && (k == Key(FieldOf(k), "0000:c1:00.0")) {
			t.Errorf("an AMD device was read as NVIDIA: %s", k)
		}
	}
}

func TestNvidiaMemNeverZeroFills(t *testing.T) {
	env := fakePCI(t, map[string]string{"0000:01:00.0": "0x10de", "0000:02:00.0": "0x10de", "0000:03:00.0": "0x10de"})
	c := &nvidiaMemCollector{now: time.Now, query: fixed(
		"00000000:01:00.0, Disabled, 0, 0, No, No, 5, 5, 16, 16\n"+
			"00000000:02:00.0, [N/A], [N/A], [N/A], [N/A], [N/A], [N/A], [N/A], [N/A], [N/A]\n"+
			"00000000:03:00.0, Enabled, [Not Supported], 0, No, No, 5, 5, 16, 16\n", nil)}
	s := collectSettled(t, c, env)

	off := Key("nvidiamem.eccUncorrected", "0000:01:00.0")
	if _, ok := s.Values[off]; ok || s.NotApplicable[off] == "" {
		t.Errorf("ECC switched off must be absent, not a zero: %v %q", s.Values[off], s.NotApplicable[off])
	}
	if _, ok := s.Values[Key("nvidiamem.pcieLinkGen", "0000:01:00.0")]; !ok {
		t.Error("ECC off must not hide the link")
	}
	none := Key("nvidiamem.remapPending", "0000:02:00.0")
	if _, ok := s.Values[none]; ok || s.NotApplicable[none] == "" {
		t.Errorf("a part with no ECC subsystem is absent with a reason: %q", s.NotApplicable[none])
	}
	ns := Key("nvidiamem.eccCorrected", "0000:03:00.0")
	if _, ok := s.Values[ns]; ok || s.NotApplicable[ns] == "" {
		t.Errorf("[Not Supported] is absent, not zero: %q", s.NotApplicable[ns])
	}
	for k := range s.Values {
		if _, both := s.Unreadable[k]; both {
			t.Errorf("%s is both read and unreadable", k)
		}
	}
}

func TestNvidiaMemFailuresAreUnreadable(t *testing.T) {
	env := fakePCI(t, map[string]string{"0000:01:00.0": "0x10de", "0000:02:00.0": "0x10de"})

	c := &nvidiaMemCollector{now: time.Now, query: fixed("", errors.New("nvidia-smi: executable file not found"))}
	s := collectSettled(t, c, env)
	if r := s.Unreadable[Key("nvidiamem.eccUncorrected", "0000:01:00.0")]; r == "" {
		t.Error("a failed nvidia-smi leaves every device unreadable with the reason")
	}

	c = &nvidiaMemCollector{now: time.Now, query: fixed("00000000:01:00.0, Enabled, 0, 0, No, No, 5, 5, 16, 16\n", nil)}
	s = collectSettled(t, c, env)
	if r := s.Unreadable[Key("nvidiamem.eccUncorrected", "0000:02:00.0")]; r != "nvidia-smi did not list this device" {
		t.Errorf("a device nvidia-smi did not list: %q", r)
	}

	c = &nvidiaMemCollector{now: time.Now, query: fixed("00000000:01:00.0, Enabled, 0\n", nil)}
	s = collectSettled(t, c, env)
	if r := s.Unreadable[Key("nvidiamem.eccCorrected", "0000:01:00.0")]; r == "" {
		t.Error("a short row is a parse failure, not values")
	}
}

func TestNvidiaMemNoNvidiaDevice(t *testing.T) {
	var calls atomic.Int32
	c := &nvidiaMemCollector{now: time.Now, query: func(context.Context) ([]byte, error) {
		calls.Add(1)
		return nil, nil
	}}
	s := NewSample()
	c.Collect(context.Background(), fakePCI(t, map[string]string{"0000:c1:00.0": "0x1002"}), s)
	if s.NotApplicable["nvidiamem.eccUncorrected"] != "no NVIDIA accelerator on the PCI bus" {
		t.Errorf("got %q", s.NotApplicable["nvidiamem.eccUncorrected"])
	}
	if calls.Load() != 0 {
		t.Error("nvidia-smi must not run on a node with no NVIDIA device")
	}
}

func TestNvidiaMemFirstSampleIsUnreadableAndReadsAreCached(t *testing.T) {
	env := fakePCI(t, map[string]string{"0000:01:00.0": "0x10de"})
	release := make(chan struct{})
	var calls atomic.Int32
	now := time.Unix(1000, 0)
	c := &nvidiaMemCollector{
		now: func() time.Time { return now },
		query: func(context.Context) ([]byte, error) {
			calls.Add(1)
			<-release
			return []byte("00000000:01:00.0, Enabled, 0, 0, No, No, 5, 5, 16, 16\n"), nil
		},
	}
	s := NewSample()
	c.Collect(context.Background(), env, s)
	if r := s.Unreadable[Key("nvidiamem.eccCorrected", "0000:01:00.0")]; r != "the first nvidia-smi read has not finished" {
		t.Errorf("before the first read: %q", r)
	}
	c.Collect(context.Background(), env, NewSample()) // still in flight: no second call
	close(release)
	collectSettled(t, c, env)
	if n := calls.Load(); n != 1 {
		t.Errorf("%d nvidia-smi calls inside the refresh interval, want 1", n)
	}
}

func TestNormalisePCI(t *testing.T) {
	for in, want := range map[string]string{
		"00000000:01:00.0": "0000:01:00.0",
		"0000:C1:00.0":     "0000:c1:00.0",
		"00000001:01:00":   "0001:01:00.0",
	} {
		if got := normalisePCI(in); got != want {
			t.Errorf("normalisePCI(%q) = %q, want %q", in, got, want)
		}
	}
}
