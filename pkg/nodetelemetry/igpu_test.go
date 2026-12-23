package nodetelemetry

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// The CPU package's integrated GPU (#1133): a Ryzen 9000-series iGPU is
// 1002:13c0, class 0x030000, bound to amdgpu, with no ras/ directory, and its
// hwmon answers. Fake sysfs in that shape, NOT captured from hardware.
const igpu = "0000:7c:00.0"

func igpuFiles() map[string]string {
	d := "bus/pci/devices/" + igpu + "/"
	return map[string]string{
		d + "class":                     "0x030000",
		d + "vendor":                    "0x1002",
		d + "device":                    "0x13c0",
		d + "driver":                    "->../../../bus/pci/drivers/amdgpu",
		d + "hwmon/hwmon3/name":         "amdgpu",
		d + "hwmon/hwmon3/temp1_input":  "41000",
		d + "hwmon/hwmon3/temp1_label":  "edge",
		d + "hwmon/hwmon3/power1_input": "71000",
		// a loaded module list, so NVIDIA's absence can be established
		"module/amdgpu/refcnt": "1",
	}
}

func withNVIDIA(files map[string]string, n int) map[string]string {
	for i := 0; i < n; i++ {
		d := "bus/pci/devices/0000:0" + string(rune('1'+i)) + ":00.0/"
		files[d+"class"] = "0x030000"
		files[d+"vendor"] = "0x10de"
		files[d+"device"] = "0x2bb1"
		files[d+"driver"] = "->../../../bus/pci/drivers/nvidia"
	}
	files["module/nvidia/refcnt"] = "4"
	return files
}

// fourNVIDIA is the gpu source over an NVML that knows withNVIDIA's devices,
// each drawing 300 W.
func fourNVIDIA() gpuCollector {
	lib := &fakeNVML{devs: map[string]*fakeGPU{}}
	for _, addr := range []string{"0000:01:00.0", "0000:02:00.0", "0000:03:00.0", "0000:04:00.0"} {
		lib.devs[addr] = &fakeGPU{temp: 45, mem: 62, mW: 300000}
	}
	return gpuCollector{nvidia: newNVIDIA(lib, nil, nil)}
}

// nodeGpuPowerW over a short window of the gpu and amdras sources.
func gpuPowerWindow(t *testing.T, root string) (power, reason string) {
	t.Helper()
	clock := time.Unix(1000, 0)
	s := New(Options{Env: Env{SysfsRoot: root}, Collectors: []Collector{fourNVIDIA(), amdRASCollector{}},
		Now: func() time.Time { clock = clock.Add(time.Second); return clock }})
	var buf bytes.Buffer
	w := s.Open("host-cpu", 1, &buf)
	for i := 0; i < 3; i++ {
		s.Sample(context.Background())
	}
	agg := s.Close(w)
	return agg.Metrics["nodeGpuPowerW"], agg.Reasons["nodeGpuPowerW"]
}

func TestIntegratedGPUFollowsTheHostinfoRule(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		// wantPower is the folded nodeGpuPowerW; wantIGPU whether the
		// integrated GPU's own readings appear in the sample at all.
		wantPower   string
		wantIGPU    bool
		wantUnread  string // a reason the iGPU's fields carry, when unreadable
		wantRASNone bool   // amdras reports no AMD accelerator node-wide
	}{
		{
			// #1133's node: 4 x RTX PRO 6000 beside a Ryzen iGPU. On main
			// nodeGpuPowerW was the iGPU's 0.071 W.
			name: "four NVIDIA GPUs and an integrated AMD GPU", files: withNVIDIA(igpuFiles(), 4),
			wantPower: "300", wantRASNone: true,
		},
		{
			// An APU node with no NVIDIA hardware: the same function is the
			// accelerator and is read.
			name: "APU alone, NVIDIA ruled out", files: igpuFiles(),
			wantPower: "0.071", wantIGPU: true,
		},
		{
			// No module list: NVIDIA neither seen nor ruled out.
			name: "APU alone, NVIDIA not ruled out",
			files: func() map[string]string {
				f := igpuFiles()
				delete(f, "module/amdgpu/refcnt")
				return f
			}(),
			wantPower: NotAvailable, wantUnread: "not established as an accelerator",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tree(t, tc.files)
			s := collect(t, fourNVIDIA(), root)
			amdRASCollector{}.Collect(context.Background(), Env{SysfsRoot: root}, s)

			_, read := s.Values["gpu.powerW[device="+igpu+"]"]
			if read != tc.wantIGPU {
				t.Errorf("iGPU power read = %v, want %v (values %v)", read, tc.wantIGPU, s.Values)
			}
			if !tc.wantIGPU {
				for k := range s.Values {
					if strings.Contains(k, igpu) {
						t.Errorf("the integrated GPU was sampled as an accelerator: %s", k)
					}
				}
			}
			if tc.wantUnread != "" {
				wantAbsent(t, s, "gpu.powerW[device="+igpu+"]", tc.wantUnread)
				wantAbsent(t, s, "amdras.umcUe[device="+igpu+"]", tc.wantUnread)
			}
			if tc.wantRASNone {
				wantAbsent(t, s, "amdras.umcUe", "no AMD accelerator")
				for k := range s.Unreadable {
					if strings.Contains(k, igpu) {
						t.Errorf("the integrated GPU beside NVIDIA is counted unreadable: %s", k)
					}
				}
				wantValue(t, s, "gpu.powerW[device=0000:01:00.0]", 300)
			}

			power, reason := gpuPowerWindow(t, root)
			if power != tc.wantPower {
				t.Errorf("nodeGpuPowerW = %q (reason %q), want %q", power, reason, tc.wantPower)
			}
		})
	}
}
