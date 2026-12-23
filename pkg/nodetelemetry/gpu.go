package nodetelemetry

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
)

// The gpu source reads each accelerator's temperature and power: the amdgpu
// hwmon device for AMD, and for NVIDIA the read the nvidiamem source shares
// (nvidiamem.go), NVML in process or nvidia-smi without it. Vendor ECC/RAS
// sources add their own files.
//
// NVML's GPU temperature (NVML_TEMPERATURE_GPU) is gpu.edgeTempC, the field the
// agent snapshot pairs it with. nvidia-smi documents it as the GPU's average
// temperature, so as gpu.junctionTempC it could pass a hotspot ceiling the part
// had crossed. gpu.junctionTempC is absent on NVIDIA. NVML 13.4 added a sensor
// for the hottest part of the die (NVML_TEMPERATURE_GPU_MAX); reading it needs
// nvmlDeviceGetTemperatureV and a rule for the drivers that predate it.
//
// Which AMD display-class function is an accelerator is pkg/hostinfo's rule,
// the one fingerprint-probe and host-health carry (#1090), not a test of its
// own: beside an NVIDIA GPU the CPU's integrated GPU is skipped, so its power
// and temperature never stand in for the accelerators' (#1133); on a node
// without NVIDIA an APU is read; where neither is established the function is
// unreadable, never folded in.
func init() {
	for _, f := range []Field{
		{Name: "gpu.edgeTempC", Kind: Gauge,
			Help: "amdgpu hwmon temperature labelled edge; NVML's GPU temperature (nvidia-smi temperature.gpu)"},
		{Name: "gpu.junctionTempC", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuJunctionTempC",
			Help: "amdgpu hwmon temperature labelled junction (hotspot)"},
		{Name: "gpu.memTempC", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuMemTempC",
			Help: "amdgpu hwmon temperature labelled mem (HBM); NVML_FI_DEV_MEMORY_TEMP (nvidia-smi temperature.memory)"},
		{Name: "gpu.powerW", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuPowerW",
			Help: "amdgpu hwmon power1_average, else power1_input (µW); NVML's power usage (nvidia-smi power.draw)"},
	} {
		f.Source, f.Instance = "gpu", "device"
		RegisterField(f)
	}
	RegisterCollector(gpuCollector{nvidia: nvidiaReads})
}

var gpuTempLabels = map[string]string{"edge": "gpu.edgeTempC", "junction": "gpu.junctionTempC", "mem": "gpu.memTempC"}

var gpuFields = []string{"gpu.edgeTempC", "gpu.junctionTempC", "gpu.memTempC", "gpu.powerW"}

// nvidiaGPUFields maps a column of the shared NVIDIA read to the field it
// fills. gpu.junctionTempC has none.
var nvidiaGPUFields = map[string]string{
	"temperature.gpu":    "gpu.edgeTempC",
	"temperature.memory": "gpu.memTempC",
	"power.draw":         "gpu.powerW",
}

const noNvidiaJunction = "NVIDIA: no junction (hotspot) sensor is read; NVML's GPU temperature is gpu.edgeTempC"

type gpuCollector struct {
	nvidia *nvidiaMemCollector
}

func (gpuCollector) Name() string { return "gpu" }

func (g gpuCollector) Collect(ctx context.Context, env Env, s *Sample) {
	root := filepath.Join(env.Sysfs(), "bus", "pci", "devices")
	ents, _ := os.ReadDir(root)
	addrs := make([]string, 0, len(ents))
	for _, e := range ents {
		addrs = append(addrs, e.Name())
	}
	sort.Strings(addrs)
	roles := hostinfo.AMDDisplayGPURoles(env.Sysfs())
	found := false
	var nvidia []string
	for _, addr := range addrs {
		dev := filepath.Join(root, addr)
		if !strings.HasPrefix(readString(filepath.Join(dev, "class")), "0x03") &&
			!strings.HasPrefix(readString(filepath.Join(dev, "class")), "0x1200") {
			continue // not a display or processing accelerator
		}
		switch readString(filepath.Join(dev, "vendor")) {
		case "0x1002":
			if role, ruled := roles[addr]; ruled && role != hostinfo.DisplayGPUAccelerator {
				if role == hostinfo.DisplayGPUUndetermined {
					found = true
					for _, f := range gpuFields {
						s.Absent(f, addr, role.String())
					}
				}
				continue
			}
			found = true
			amdgpuHwmon(dev, addr, s)
		case "0x10de":
			found = true
			nvidia = append(nvidia, addr)
			s.Absent("gpu.junctionTempC", addr, noNvidiaJunction)
		}
	}
	if len(nvidia) > 0 {
		g.nvidia.collectLive(ctx, nvidia, s)
	}
	if !found {
		for _, f := range gpuFields {
			s.Absent(f, "", "no AMD or NVIDIA accelerator on the PCI bus")
		}
	}
}

func amdgpuHwmon(dev, addr string, s *Sample) {
	hw, _ := filepath.Glob(filepath.Join(dev, "hwmon", "hwmon*"))
	sortNumeric(hw)
	var dir string
	for _, d := range hw {
		if readString(filepath.Join(d, "name")) == "amdgpu" {
			dir = d
			break
		}
	}
	if dir == "" {
		for _, f := range gpuFields {
			s.Absent(f, addr, "no amdgpu hwmon device (driver not bound)")
		}
		return
	}
	got := map[string]bool{}
	for _, t := range hwmonTemps(dir) {
		f, ok := gpuTempLabels[t.label]
		if !ok {
			continue
		}
		got[f] = true
		if t.err != nil {
			s.Unread(f, addr, why(dir, t.err))
			continue
		}
		s.Set(f, addr, t.c)
	}
	for label, f := range gpuTempLabels {
		if !got[f] {
			s.Absent(f, addr, dir+": no temperature labelled "+label)
		}
	}
	for _, name := range []string{"power1_average", "power1_input"} {
		if v, err := readInt(filepath.Join(dir, name)); err == nil {
			s.Set("gpu.powerW", addr, float64(v)/1e6)
			return
		}
	}
	s.Unread("gpu.powerW", addr, dir+": neither power1_average nor power1_input is readable")
}
