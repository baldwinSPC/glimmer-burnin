package nodetelemetry

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nvml"
)

// The gpu source reads each accelerator's temperature and power. AMD parts
// are read from the amdgpu hwmon device. NVIDIA parts are read through NVML in
// process, else nvidia-smi, from a cache refreshed in the background
// (gpunvidia.go), because nvmlInit can take seconds and Collect must not.
// Vendor ECC/RAS sources add their own files.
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
			Help: "amdgpu hwmon temperature labelled edge; NVIDIA: the NVML GPU die temperature (nvidia-smi temperature.gpu)"},
		{Name: "gpu.junctionTempC", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuJunctionTempC",
			Help: "amdgpu hwmon temperature labelled junction (hotspot); NVIDIA: NVML_TEMPERATURE_GPU_MAX (NVML v615 and later), n/a where the driver or part lacks it"},
		{Name: "gpu.memTempC", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuMemTempC",
			Help: "amdgpu hwmon temperature labelled mem (HBM)"},
		{Name: "gpu.powerW", Kind: Gauge, Fold: FoldMax, Metric: "nodeGpuPowerW",
			Help: "amdgpu hwmon power1_average, else power1_input (µW); NVIDIA: NVML power usage (nvidia-smi power.draw)"},
	} {
		f.Source, f.Instance = "gpu", "device"
		RegisterField(f)
	}
	RegisterCollector(gpuCollector{nvidia: newNvidiaGPU(nvml.Default().Read, queryNvidiaGPU)})
}

var gpuTempLabels = map[string]string{"edge": "gpu.edgeTempC", "junction": "gpu.junctionTempC", "mem": "gpu.memTempC"}

var gpuFields = []string{"gpu.edgeTempC", "gpu.junctionTempC", "gpu.memTempC", "gpu.powerW"}

type gpuCollector struct {
	// nvidia reads NVIDIA devices; nil leaves them unreadable.
	nvidia *nvidiaGPU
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
		}
	}
	if len(nvidia) > 0 {
		if g.nvidia != nil {
			g.nvidia.collect(ctx, nvidia, s)
		} else {
			for _, addr := range nvidia {
				for _, f := range gpuFields {
					s.Unread(f, addr, "NVIDIA: no reader configured")
				}
			}
		}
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
