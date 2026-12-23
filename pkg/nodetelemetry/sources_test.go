package nodetelemetry

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tree builds a fake sysfs: each key is a path under the root, each value
// the file's content. A value starting "->" is a symlink target.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, v := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(v, "->"); ok {
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(full, []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func collect(t *testing.T, c Collector, root string) *Sample {
	t.Helper()
	s := NewSample()
	c.Collect(context.Background(), Env{SysfsRoot: root}, s)
	return s
}

func wantValue(t *testing.T, s *Sample, key string, want float64) {
	t.Helper()
	got, ok := s.Values[key]
	if !ok {
		t.Errorf("%s not read (unreadable: %q)", key, s.Unreadable[key])
		return
	}
	if got != want {
		t.Errorf("%s = %v, want %v", key, got, want)
	}
}

// wantAbsent asserts key is absent by design (not a failed read) with a reason.
func wantAbsent(t *testing.T, s *Sample, key, reasonPart string) {
	t.Helper()
	if v, ok := s.Values[key]; ok {
		t.Errorf("%s = %v, want absent (a value must never stand in for a source the node lacks)", key, v)
		return
	}
	if r, ok := s.Unreadable[key]; ok {
		t.Errorf("%s is a failed read (%q), want absent by design", key, r)
		return
	}
	r, ok := s.NotApplicable[key]
	if !ok || !strings.Contains(r, reasonPart) {
		t.Errorf("%s absent reason = %q (present %v), want it to mention %q", key, r, ok, reasonPart)
	}
}

func wantUnread(t *testing.T, s *Sample, key, reasonPart string) {
	t.Helper()
	if v, ok := s.Values[key]; ok {
		t.Errorf("%s = %v, want unreadable (a value must never stand in for a read that failed)", key, v)
		return
	}
	r, ok := s.Unreadable[key]
	if !ok || !strings.Contains(r, reasonPart) {
		t.Errorf("%s unreadable reason = %q (present %v), want it to mention %q", key, r, ok, reasonPart)
	}
}

func TestCPUCollectorIntel(t *testing.T) {
	root := tree(t, map[string]string{
		"class/hwmon/hwmon1/name":                                         "coretemp",
		"class/hwmon/hwmon1/temp1_input":                                  "71000",
		"class/hwmon/hwmon1/temp1_label":                                  "Package id 0",
		"class/hwmon/hwmon1/temp2_input":                                  "65000",
		"class/hwmon/hwmon1/temp2_label":                                  "Core 0",
		"class/hwmon/hwmon2/name":                                         "coretemp",
		"class/hwmon/hwmon2/temp1_input":                                  "68500",
		"class/hwmon/hwmon2/temp1_label":                                  "Package id 1",
		"devices/system/cpu/cpu0/thermal_throttle/core_throttle_count":    "3",
		"devices/system/cpu/cpu0/thermal_throttle/package_throttle_count": "7",
		"devices/system/cpu/cpu0/topology/physical_package_id":            "0",
		"devices/system/cpu/cpu0/cpufreq/scaling_cur_freq":                "3000000",
		"devices/system/cpu/cpu1/thermal_throttle/core_throttle_count":    "0",
		"devices/system/cpu/cpu1/thermal_throttle/package_throttle_count": "7",
		"devices/system/cpu/cpu1/topology/physical_package_id":            "0",
		"devices/system/cpu/cpu1/cpufreq/scaling_cur_freq":                "800000",
		"devices/system/cpu/cpu2/topology/physical_package_id":            "1",
		"devices/system/cpu/cpu2/cpufreq/scaling_cur_freq":                "2000000",
		"devices/system/cpu/cpu3/online":                                  "0",
		"class/powercap/intel-rapl:0/name":                                "package-0",
		"class/powercap/intel-rapl:0/energy_uj":                           "1000000",
		"class/powercap/intel-rapl:0/max_energy_range_uj":                 "262143328850",
		"class/powercap/intel-rapl:0:0/name":                              "core",
	})
	clock := time.Unix(0, 0)
	c := &cpuCollector{now: func() time.Time { return clock }}
	s := collect(t, c, root)
	wantValue(t, s, "cpu.packageTempC[package=0]", 71)
	wantValue(t, s, "cpu.packageTempC[package=1]", 68.5)
	if _, ok := s.Values["cpu.packageTempC[package=Core 0]"]; ok {
		t.Error("a core sensor was read as a package")
	}
	wantValue(t, s, "cpu.coreThrottleEvents[cpu=0]", 3)
	wantValue(t, s, "cpu.coreThrottleEvents[cpu=1]", 0)
	wantUnread(t, s, "cpu.coreThrottleEvents[cpu=2]", "absent")
	if _, ok := s.Unreadable["cpu.coreThrottleEvents[cpu=3]"]; ok {
		t.Error("an offline CPU was counted as a gap")
	}
	wantValue(t, s, "cpu.packageThrottleEvents[package=0]", 7)
	wantValue(t, s, "cpu.freqMinMHz", 800)
	wantValue(t, s, "cpu.freqMedianMHz", 2000)
	wantUnread(t, s, "cpu.packagePowerW[package=0]", "first RAPL reading")

	// Two seconds and 300 J later: 150 W.
	clock = clock.Add(2 * time.Second)
	if err := os.WriteFile(filepath.Join(root, "class/powercap/intel-rapl:0/energy_uj"), []byte("301000000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s = collect(t, c, root)
	wantValue(t, s, "cpu.packagePowerW[package=0]", 150)

	// The counter wraps: 1 s later it reads 0.5e6 µJ below where it was.
	clock = clock.Add(time.Second)
	if err := os.WriteFile(filepath.Join(root, "class/powercap/intel-rapl:0/energy_uj"), []byte("300500000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s = collect(t, c, root)
	if v := s.Values["cpu.packagePowerW[package=0]"]; v < 262000 {
		t.Errorf("wrapped RAPL counter read %v W; want the increase across max_energy_range_uj", v)
	}
}

func TestCPUCollectorAMDAndNothing(t *testing.T) {
	root := tree(t, map[string]string{
		"class/hwmon/hwmon0/name":                              "k10temp",
		"class/hwmon/hwmon0/temp1_input":                       "55000",
		"class/hwmon/hwmon0/temp1_label":                       "Tctl",
		"class/hwmon/hwmon0/temp2_input":                       "45000",
		"class/hwmon/hwmon0/temp2_label":                       "Tdie",
		"class/hwmon/hwmon3/name":                              "k10temp",
		"class/hwmon/hwmon3/temp1_input":                       "52000",
		"class/hwmon/hwmon3/temp1_label":                       "Tctl",
		"devices/system/cpu/cpu0/topology/physical_package_id": "0",
	})
	s := collect(t, &cpuCollector{now: time.Now}, root)
	wantValue(t, s, "cpu.packageTempC[package=0]", 45) // Tdie beats Tctl
	wantValue(t, s, "cpu.packageTempC[package=1]", 52)
	wantAbsent(t, s, "cpu.coreThrottleEvents", "Intel-only")
	wantAbsent(t, s, "cpu.freqMinMHz", "no cpufreq")
	wantAbsent(t, s, "cpu.packagePowerW", "no powercap")

	s = collect(t, &cpuCollector{now: time.Now}, t.TempDir())
	wantAbsent(t, s, "cpu.packageTempC", "no coretemp or k10temp")
}

func TestEDACCollector(t *testing.T) {
	root := tree(t, map[string]string{
		"devices/system/edac/mc/mc0/ce_count": "4",
		"devices/system/edac/mc/mc0/ue_count": "0",
		"devices/system/edac/mc/mc1/ce_count": "1",
	})
	s := collect(t, edacCollector{}, root)
	wantValue(t, s, "edac.correctedErrors[mc=0]", 4)
	wantValue(t, s, "edac.uncorrectedErrors[mc=0]", 0)
	wantValue(t, s, "edac.correctedErrors[mc=1]", 1)
	wantUnread(t, s, "edac.uncorrectedErrors[mc=1]", "absent")

	s = collect(t, edacCollector{}, t.TempDir())
	wantAbsent(t, s, "edac.correctedErrors", "no EDAC")
	wantAbsent(t, s, "edac.uncorrectedErrors", "no EDAC")
}

func TestNVMeCollector(t *testing.T) {
	root := tree(t, map[string]string{
		"class/hwmon/hwmon4/name":        "nvme",
		"class/hwmon/hwmon4/device":      "->../../nvme/nvme0",
		"class/hwmon/hwmon4/temp1_input": "41850",
		"class/hwmon/hwmon4/temp1_label": "Composite",
		"class/hwmon/hwmon4/temp1_alarm": "0",
		"class/hwmon/hwmon4/temp2_input": "60000",
		"class/hwmon/hwmon4/temp2_label": "Sensor 1",
		"class/hwmon/hwmon5/name":        "nvme",
		"class/hwmon/hwmon5/device":      "->../../nvme/nvme1",
		"class/hwmon/hwmon5/temp1_input": "77000",
		"class/hwmon/hwmon5/temp1_alarm": "1",
	})
	s := collect(t, nvmeCollector{}, root)
	wantValue(t, s, "nvme.compositeTempC[nvme=nvme0]", 41.85)
	wantValue(t, s, "nvme.tempAlarm[nvme=nvme0]", 0)
	wantValue(t, s, "nvme.compositeTempC[nvme=nvme1]", 77)
	wantValue(t, s, "nvme.tempAlarm[nvme=nvme1]", 1)

	s = collect(t, nvmeCollector{}, tree(t, map[string]string{"class/nvme/nvme0/model": "x"}))
	wantAbsent(t, s, "nvme.compositeTempC", "CONFIG_NVME_HWMON")
	s = collect(t, nvmeCollector{}, t.TempDir())
	wantAbsent(t, s, "nvme.compositeTempC", "no NVMe controller")
}

func TestNICCollector(t *testing.T) {
	root := tree(t, map[string]string{
		"class/net/lo/type": "772",
		"class/net/eth0/device/hwmon/hwmon7/temp1_input": "58000",
		"class/net/eth0/device/hwmon/hwmon7/temp2_input": "61000",
		"class/net/ib0/device/hwmon/hwmon8/name":         "mlx5",
	})
	s := collect(t, nicCollector{}, root)
	wantValue(t, s, "nic.tempC[netdev=eth0]", 61)
	wantAbsent(t, s, "nic.tempC[netdev=ib0]", "no temperature sensor")
	if _, ok := s.Unreadable["nic.tempC[netdev=lo]"]; ok {
		t.Error("a virtual interface was counted as a gap")
	}
	s = collect(t, nicCollector{}, tree(t, map[string]string{"class/net/lo/type": "772"}))
	wantAbsent(t, s, "nic.tempC", "no network device")
}

func TestThermalCollector(t *testing.T) {
	root := tree(t, map[string]string{
		"class/thermal/thermal_zone0/type": "acpitz",
		"class/thermal/thermal_zone0/temp": "27800",
		"class/thermal/thermal_zone1/type": "x86_pkg_temp",
	})
	s := collect(t, thermalCollector{}, root)
	wantValue(t, s, "thermal.zoneTempC[zone=acpitz-0]", 27.8)
	wantUnread(t, s, "thermal.zoneTempC[zone=x86_pkg_temp-1]", "absent")
	s = collect(t, thermalCollector{}, t.TempDir())
	wantAbsent(t, s, "thermal.zoneTempC", "no thermal zone")
}

func TestGPUCollector(t *testing.T) {
	const amd, nv, bare = "0000:41:00.0", "0000:c1:00.0", "0000:05:00.0"
	root := tree(t, map[string]string{
		"bus/pci/devices/" + amd + "/class":                     "0x038000",
		"bus/pci/devices/" + amd + "/vendor":                    "0x1002",
		"bus/pci/devices/" + amd + "/hwmon/hwmon9/name":         "amdgpu",
		"bus/pci/devices/" + amd + "/hwmon/hwmon9/temp1_input":  "40000",
		"bus/pci/devices/" + amd + "/hwmon/hwmon9/temp1_label":  "edge",
		"bus/pci/devices/" + amd + "/hwmon/hwmon9/temp2_input":  "52000",
		"bus/pci/devices/" + amd + "/hwmon/hwmon9/temp2_label":  "junction",
		"bus/pci/devices/" + amd + "/hwmon/hwmon9/power1_input": "512000000",
		"bus/pci/devices/" + nv + "/class":                      "0x030200",
		"bus/pci/devices/" + nv + "/vendor":                     "0x10de",
		"bus/pci/devices/" + bare + "/class":                    "0x120000",
		"bus/pci/devices/" + bare + "/vendor":                   "0x1002",
		"bus/pci/devices/0000:00:1f.0/class":                    "0x060100",
		"bus/pci/devices/0000:00:1f.0/vendor":                   "0x8086",
	})
	lib := &fakeNVML{devs: map[string]*fakeGPU{nv: {temp: 45, mem: 62, mW: 120500}}}
	s := collect(t, gpuCollector{nvidia: newNVIDIA(lib, nil, nil)}, root)
	wantValue(t, s, "gpu.edgeTempC[device="+amd+"]", 40)
	wantValue(t, s, "gpu.junctionTempC[device="+amd+"]", 52)
	wantAbsent(t, s, "gpu.memTempC[device="+amd+"]", "no temperature labelled mem")
	wantValue(t, s, "gpu.powerW[device="+amd+"]", 512)
	wantAbsent(t, s, "gpu.junctionTempC[device="+nv+"]", "NVML")
	wantValue(t, s, "gpu.edgeTempC[device="+nv+"]", 45)
	wantValue(t, s, "gpu.memTempC[device="+nv+"]", 62)
	wantValue(t, s, "gpu.powerW[device="+nv+"]", 120.5)
	if len(lib.asked) != 1 || lib.asked[0] != nv {
		t.Errorf("NVML was asked for %q, want only the NVIDIA device", lib.asked)
	}
	wantAbsent(t, s, "gpu.powerW[device="+bare+"]", "no amdgpu hwmon")
	for k := range s.Unreadable {
		if strings.Contains(k, "1f.0") {
			t.Errorf("a non-accelerator was sampled: %s", k)
		}
	}
	s = collect(t, gpuCollector{}, t.TempDir())
	wantAbsent(t, s, "gpu.junctionTempC", "no AMD or NVIDIA accelerator")
}

// Every registered collector, run against an empty tree, reports every one
// of its fields unreadable with a reason, and writes no value.
func TestEmptyNodeIsUnreadableNeverZero(t *testing.T) {
	smp := NewSample()
	for _, c := range Collectors() {
		c.Collect(context.Background(), Env{SysfsRoot: t.TempDir()}, smp)
	}
	if len(smp.Values) != 0 {
		t.Errorf("an empty node produced values: %v", smp.Values)
	}
	for _, f := range Fields() {
		if smp.Unreadable[f.Name] == "" && smp.NotApplicable[f.Name] == "" {
			t.Errorf("%s: no unreadable or absent reason on an empty node", f.Name)
		}
	}
}
