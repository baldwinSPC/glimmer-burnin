package nodetelemetry

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func init() {
	for _, f := range []Field{
		{Name: "cpu.packageTempC", Instance: "package", Kind: Gauge, Fold: FoldMax, Metric: "nodeCpuPackageTempC",
			Help: "CPU package temperature: coretemp 'Package id N', or k10temp Tdie (else Tctl) per socket"},
		{Name: "cpu.coreThrottleEvents", Instance: "cpu", Kind: Counter, Fold: FoldIncrease, Metric: "nodeCpuCoreThrottleEvents",
			Help: "cpuN/thermal_throttle/core_throttle_count"},
		{Name: "cpu.packageThrottleEvents", Instance: "package", Kind: Counter, Fold: FoldIncrease, Metric: "nodeCpuPackageThrottleEvents",
			Help: "thermal_throttle/package_throttle_count, read from the first CPU of each physical package"},
		{Name: "cpu.freqMinMHz", Kind: Gauge, Fold: FoldMin, Metric: "nodeCpuFreqMinMHz",
			Help: "lowest cpufreq scaling_cur_freq over online CPUs"},
		{Name: "cpu.freqMedianMHz", Kind: Gauge,
			Help: "median cpufreq scaling_cur_freq over online CPUs"},
		{Name: "cpu.packagePowerW", Instance: "package", Kind: Gauge, Fold: FoldMax, Metric: "nodeCpuPackagePowerW",
			Help: "RAPL package power from the increase of powercap intel-rapl:N/energy_uj since the previous sample"},
	} {
		f.Source = "cpu"
		RegisterField(f)
	}
	RegisterCollector(&cpuCollector{now: time.Now})
}

type raplPrev struct {
	uj float64
	at time.Time
}

type cpuCollector struct {
	now  func() time.Time
	prev map[string]raplPrev
}

func (*cpuCollector) Name() string { return "cpu" }

func (c *cpuCollector) Collect(_ context.Context, env Env, s *Sample) {
	sys := env.Sysfs()
	cpuPackageTemps(sys, s)
	cpus, _ := filepath.Glob(filepath.Join(sys, "devices", "system", "cpu", "cpu[0-9]*"))
	sortNumeric(cpus)
	cpuThrottle(cpus, s)
	cpuFreq(cpus, s)
	c.rapl(sys, s)
}

func cpuPackageTemps(sys string, s *Sample) {
	found := false
	k10 := 0
	for _, h := range hwmons(sys) {
		switch h.name {
		case "coretemp":
			for _, t := range hwmonTemps(h.dir) {
				id, ok := strings.CutPrefix(t.label, "Package id ")
				if !ok {
					continue
				}
				found = true
				if t.err != nil {
					s.Unread("cpu.packageTempC", id, why(h.dir, t.err))
					continue
				}
				s.Set("cpu.packageTempC", id, t.c)
			}
		case "k10temp":
			// One k10temp device per socket, in hwmon order. Tdie is the die
			// temperature; Tctl carries a per-SKU offset on some parts and is
			// the fallback where there is no Tdie.
			id := strconv.Itoa(k10)
			k10++
			var pick *hwmonTemp
			ts := hwmonTemps(h.dir)
			for i := range ts {
				if ts[i].label == "Tdie" || (ts[i].label == "Tctl" && pick == nil) {
					pick = &ts[i]
				}
			}
			if pick == nil {
				continue
			}
			found = true
			if pick.err != nil {
				s.Unread("cpu.packageTempC", id, why(h.dir, pick.err))
				continue
			}
			s.Set("cpu.packageTempC", id, pick.c)
		}
	}
	if !found {
		s.Unread("cpu.packageTempC", "", "no coretemp or k10temp hwmon device with a package sensor")
	}
}

func cpuThrottle(cpus []string, s *Sample) {
	seen := false
	failed := map[string]string{}
	seenPkg := map[string]bool{}
	for _, d := range cpus {
		tt := filepath.Join(d, "thermal_throttle")
		id := strconv.Itoa(numericSuffix(filepath.Base(d)))
		v, err := readInt(filepath.Join(tt, "core_throttle_count"))
		if err != nil {
			if readString(filepath.Join(d, "online")) == "0" {
				continue // an offline CPU has no thermal_throttle directory
			}
			failed[id] = why(tt, err)
			continue
		}
		seen = true
		s.Set("cpu.coreThrottleEvents", id, float64(v))
		pkg := readString(filepath.Join(d, "topology", "physical_package_id"))
		if pkg == "" || seenPkg[pkg] {
			continue
		}
		seenPkg[pkg] = true
		if pv, err := readInt(filepath.Join(tt, "package_throttle_count")); err == nil {
			s.Set("cpu.packageThrottleEvents", pkg, float64(pv))
		} else {
			s.Unread("cpu.packageThrottleEvents", pkg, why(tt, err))
		}
	}
	if seen {
		// Some CPUs have counters and these do not: each one is a gap.
		for id, r := range failed {
			s.Unread("cpu.coreThrottleEvents", id, r)
		}
	} else {
		const r = "no cpuN/thermal_throttle counters (the therm_throt driver is Intel-only)"
		s.Unread("cpu.coreThrottleEvents", "", r)
		s.Unread("cpu.packageThrottleEvents", "", r)
	}
}

func cpuFreq(cpus []string, s *Sample) {
	var mhz []float64
	for _, d := range cpus {
		if v, err := readInt(filepath.Join(d, "cpufreq", "scaling_cur_freq")); err == nil {
			mhz = append(mhz, float64(v)/1000)
		}
	}
	if len(mhz) == 0 {
		const r = "no cpufreq scaling_cur_freq (no cpufreq driver, or a VM)"
		s.Unread("cpu.freqMinMHz", "", r)
		s.Unread("cpu.freqMedianMHz", "", r)
		return
	}
	sort.Float64s(mhz)
	s.Set("cpu.freqMinMHz", "", mhz[0])
	n := len(mhz)
	med := mhz[n/2]
	if n%2 == 0 {
		med = (mhz[n/2-1] + mhz[n/2]) / 2
	}
	s.Set("cpu.freqMedianMHz", "", med)
}

// rapl reads the top-level powercap zones (intel-rapl:N, one per package; the
// AMD driver registers under the same name) and turns the energy increase
// since the previous sample into watts. The first sample of a zone has no
// interval and is unreadable with that reason.
func (c *cpuCollector) rapl(sys string, s *Sample) {
	zones, _ := filepath.Glob(filepath.Join(sys, "class", "powercap", "intel-rapl:[0-9]*"))
	sortNumeric(zones)
	if c.prev == nil {
		c.prev = map[string]raplPrev{}
	}
	got := false
	for _, z := range zones {
		if strings.Count(filepath.Base(z), ":") != 1 {
			continue // a subzone (core, uncore, dram)
		}
		name := readString(filepath.Join(z, "name"))
		id, ok := strings.CutPrefix(name, "package-")
		if !ok {
			continue
		}
		got = true
		uj, err := readInt(filepath.Join(z, "energy_uj"))
		if err != nil {
			// energy_uj is root-only on kernels patched for CVE-2020-8694.
			s.Unread("cpu.packagePowerW", id, why(z, err))
			continue
		}
		now := c.now()
		p, had := c.prev[id]
		c.prev[id] = raplPrev{uj: float64(uj), at: now}
		dt := now.Sub(p.at).Seconds()
		if !had || dt <= 0 {
			s.Unread("cpu.packagePowerW", id, "first RAPL reading: no interval yet")
			continue
		}
		d := float64(uj) - p.uj
		if d < 0 {
			wrap, err := readInt(filepath.Join(z, "max_energy_range_uj"))
			if err != nil || wrap <= 0 {
				s.Unread("cpu.packagePowerW", id, "energy_uj wrapped and max_energy_range_uj is unreadable")
				continue
			}
			d += float64(wrap)
		}
		s.Set("cpu.packagePowerW", id, d/1e6/dt)
	}
	if !got {
		s.Unread("cpu.packagePowerW", "", "no powercap intel-rapl package zone")
	}
}
