// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// countingEthtool is a FabricEthtool that counts its calls. Module fails with
// the kernel's error for an interface in failUntil until the test's clock
// reaches that time, and returns a readable EEPROM otherwise.
type countingEthtool struct {
	now       func() time.Time
	eeprom    []byte
	failUntil map[string]time.Time

	mu     sync.Mutex
	stats  map[string]int
	module map[string]int
}

func (f *countingEthtool) Stats(iface string) (map[string]uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats[iface]++
	return map[string]uint64{"rx_symbol_err_phy": 0}, nil
}

func (f *countingEthtool) Module(iface string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.module[iface]++
	if until, ok := f.failUntil[iface]; ok && f.now().Before(until) {
		return nil, syscall.EIO
	}
	return f.eeprom, nil
}

func (f *countingEthtool) calls(m map[string]int, iface string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return m[iface]
}

// fabricBackoffRun samples a node with two ACTIVE ports, mlx5_0/1 on eth0
// (whose module read fails until failFor has passed) and mlx5_1/1 on eth1
// (readable), n times one second apart. It returns each sample with its time
// offset and the fake.
func fabricBackoffRun(t *testing.T, failFor time.Duration, n int) ([]*Sample, *countingEthtool) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "fabriccounters", "testdata", "optics", "qsfp28-healthy.hex"))
	if err != nil {
		t.Fatal(err)
	}
	eeprom, err := hex.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	if err != nil {
		t.Fatal(err)
	}
	root := tree(t, map[string]string{
		"class/infiniband/mlx5_0/ports/1/state":                 "4: ACTIVE",
		"class/infiniband/mlx5_0/ports/1/counters/symbol_error": "0",
		"class/infiniband/mlx5_0/device/net/eth0/mtu":           "1500",
		"class/infiniband/mlx5_1/ports/1/state":                 "4: ACTIVE",
		"class/infiniband/mlx5_1/ports/1/counters/symbol_error": "0",
		"class/infiniband/mlx5_1/device/net/eth1/mtu":           "1500",
	})
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	fake := &countingEthtool{
		now: clock, eeprom: eeprom,
		failUntil: map[string]time.Time{"eth0": start.Add(failFor)},
		stats:     map[string]int{}, module: map[string]int{},
	}
	c := newFabricCollector(fake, clock)
	out := make([]*Sample, 0, n)
	for i := range n {
		now = start.Add(time.Duration(i) * time.Second)
		out = append(out, collect(t, c, root))
	}
	return out, fake
}

var fabricOpticKeys = []string{"fabric.opticTempC", "fabric.opticRxPowerMinDbm", "fabric.opticAlarms"}

// TestFabricCollectorBacksOffAFailingModule is #1280: a module whose EEPROM
// the driver refuses is asked again at most once a minute, not every second.
func TestFabricCollectorBacksOffAFailingModule(t *testing.T) {
	const n = 120
	samples, fake := fabricBackoffRun(t, 24*time.Hour, n)

	t.Run("the failing module is asked at most 3 times in 120 samples", func(t *testing.T) {
		if got := fake.calls(fake.module, "eth0"); got > 3 {
			t.Errorf("Module(eth0) called %d times in %d samples one second apart, want at most 3", got, n)
		}
	})
	t.Run("every sample carries the optic fields unread with the kernel's error", func(t *testing.T) {
		for i, s := range samples {
			for _, f := range fabricOpticKeys {
				key := f + "[port=mlx5_0/1]"
				if v, ok := s.Values[key]; ok {
					t.Fatalf("sample %d: %s = %v, want unread", i, key, v)
				}
				if r := s.Unreadable[key]; !strings.Contains(r, syscall.EIO.Error()) {
					t.Fatalf("sample %d: %s reason = %q, want it to name the kernel's error %q", i, key, r, syscall.EIO.Error())
				}
			}
		}
	})
	t.Run("a readable module on a second port is read on every sample", func(t *testing.T) {
		if got := fake.calls(fake.module, "eth1"); got != n {
			t.Errorf("Module(eth1) called %d times, want %d", got, n)
		}
		for i, s := range samples {
			if _, ok := s.Values["fabric.opticTempC[port=mlx5_1/1]"]; !ok {
				t.Fatalf("sample %d: readable port's opticTempC unread: %q", i, s.Unreadable["fabric.opticTempC[port=mlx5_1/1]"])
			}
		}
	})
	t.Run("Stats is read on every sample for both ports", func(t *testing.T) {
		for _, nd := range []string{"eth0", "eth1"} {
			if got := fake.calls(fake.stats, nd); got != n {
				t.Errorf("Stats(%s) called %d times, want %d", nd, got, n)
			}
		}
	})
}

// TestFabricCollectorRereadsARecoveredModule: once the module reads again,
// the optic fields come back within a minute.
func TestFabricCollectorRereadsARecoveredModule(t *testing.T) {
	const recover = 90
	samples, _ := fabricBackoffRun(t, recover*time.Second, 180)
	for i := recover; i < len(samples); i++ {
		if _, ok := samples[i].Values["fabric.opticTempC[port=mlx5_0/1]"]; ok {
			if i-recover > 60 {
				t.Errorf("optic fields set %ds after the module recovered, want within a minute", i-recover)
			}
			return
		}
	}
	t.Errorf("optic fields never set in %ds after the module recovered at %ds", len(samples)-recover, recover)
}
