package nodeagent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
)

// sampleTelemetry takes one reading of every accelerator in the inventory.
//
// AMD parts are read from the amdgpu hwmon files in sysfs, which need no
// privilege. NVIDIA parts are read with ONE nvidia-smi call for the whole
// host, never one per GPU: on a large node the per-GPU process start is the
// cost that made shelling out too slow. In-process NVML is the follow-up that
// removes the process entirely.
func sampleTelemetry(ctx context.Context, sysfsRoot string, accels []hostinfo.Accelerator, smi smiFunc) Telemetry {
	var t Telemetry
	var nvidia []hostinfo.Accelerator
	for _, a := range accels {
		switch a.Vendor {
		case "amd":
			t.Devices = append(t.Devices, amdSample(sysfsRoot, a))
		case "nvidia":
			nvidia = append(nvidia, a)
		}
	}
	if len(nvidia) > 0 {
		readings, err := smi(ctx)
		if err != nil {
			t.Unavailable = append(t.Unavailable, "nvidia-smi: "+err.Error())
		}
		for _, a := range nvidia {
			s := DeviceSample{PCIAddress: a.PCIAddress, Vendor: a.Vendor, Source: "nvidia-smi"}
			if r, ok := readings[normalisePCI(a.PCIAddress)]; ok {
				s.TemperatureC, s.PowerW = r.TemperatureC, r.PowerW
			}
			t.Devices = append(t.Devices, s)
		}
	}
	sort.Slice(t.Devices, func(i, j int) bool { return t.Devices[i].PCIAddress < t.Devices[j].PCIAddress })
	return t
}

// amdSample reads the first hwmon directory under the device. temp1 is the
// edge sensor; power1_average is what amdgpu reports on most parts and
// power1_input on newer ones.
func amdSample(sysfsRoot string, a hostinfo.Accelerator) DeviceSample {
	s := DeviceSample{PCIAddress: a.PCIAddress, Vendor: a.Vendor, Source: "sysfs-hwmon"}
	dirs, _ := filepath.Glob(filepath.Join(sysfsRoot, "bus", "pci", "devices", a.PCIAddress, "hwmon", "hwmon*"))
	if len(dirs) == 0 {
		return s
	}
	sort.Strings(dirs)
	d := dirs[0]
	if v, ok := readScaled(filepath.Join(d, "temp1_input"), 1000); ok {
		s.TemperatureC = &v
	}
	for _, name := range []string{"power1_average", "power1_input"} {
		if v, ok := readScaled(filepath.Join(d, name), 1e6); ok {
			s.PowerW = &v
			break
		}
	}
	return s
}

func readScaled(path string, div float64) (float64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return float64(n) / div, true
}

type smiReading struct {
	TemperatureC *float64
	PowerW       *float64
}

// smiFunc returns readings keyed by normalised PCI address.
type smiFunc func(ctx context.Context) (map[string]smiReading, error)

// nvidiaSMI runs nvidia-smi once for every GPU on the host.
func nvidiaSMI(ctx context.Context) (map[string]smiReading, error) {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return nil, fmt.Errorf("not on PATH")
	}
	out, err := exec.CommandContext(ctx, path,
		"--query-gpu=pci.bus_id,temperature.gpu,power.draw",
		"--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, err
	}
	return parseSMI(string(out)), nil
}

// parseSMI reads "00000000:01:00.0, 45, 120.50" lines. A field nvidia-smi
// cannot read prints as "[N/A]" or similar and is left nil.
func parseSMI(out string) map[string]smiReading {
	m := map[string]smiReading{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, ",")
		if len(f) != 3 {
			continue
		}
		var r smiReading
		if v, err := strconv.ParseFloat(strings.TrimSpace(f[1]), 64); err == nil {
			r.TemperatureC = &v
		}
		if v, err := strconv.ParseFloat(strings.TrimSpace(f[2]), 64); err == nil {
			r.PowerW = &v
		}
		m[normalisePCI(strings.TrimSpace(f[0]))] = r
	}
	return m
}

// normalisePCI maps nvidia-smi's eight-digit PCI domain ("00000000:01:00.0")
// and sysfs's four-digit one ("0000:01:00.0") to one lower-case form.
func normalisePCI(addr string) string {
	addr = strings.ToLower(addr)
	dom, rest, ok := strings.Cut(addr, ":")
	if !ok {
		return addr
	}
	if n, err := strconv.ParseUint(dom, 16, 32); err == nil {
		return fmt.Sprintf("%04x:%s", n, rest)
	}
	return addr
}
