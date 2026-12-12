package nodetelemetry

import (
	"context"
	"os"
	"path/filepath"
	"sort"
)

func init() {
	RegisterField(Field{Name: "nic.tempC", Source: "nic", Instance: "netdev", Kind: Gauge,
		Fold: FoldMax, Metric: "nodeNicTempC",
		Help: "NIC ASIC temperature: the hottest tempN_input of the hwmon device under /sys/class/net/<dev>/device. Optic (DOM) temperature needs ethtool -m and is not read here"})
	RegisterCollector(nicCollector{})
}

type nicCollector struct{}

func (nicCollector) Name() string { return "nic" }

func (nicCollector) Collect(_ context.Context, env Env, s *Sample) {
	ents, _ := os.ReadDir(filepath.Join(env.Sysfs(), "class", "net"))
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	found := false
	for _, dev := range names {
		hw, _ := filepath.Glob(filepath.Join(env.Sysfs(), "class", "net", dev, "device", "hwmon", "hwmon*"))
		sortNumeric(hw)
		if len(hw) == 0 {
			continue // virtual, or a NIC whose driver exposes no hwmon
		}
		found = true
		have, hottest := false, 0.0
		var lastErr string
		for _, d := range hw {
			for _, t := range hwmonTemps(d) {
				if t.err != nil {
					lastErr = why(d, t.err)
					continue
				}
				if !have || t.c > hottest {
					have, hottest = true, t.c
				}
			}
		}
		switch {
		case have:
			s.Set("nic.tempC", dev, hottest)
		case lastErr != "":
			s.Unread("nic.tempC", dev, lastErr)
		default:
			s.Unread("nic.tempC", dev, "hwmon device has no temperature sensor")
		}
	}
	if !found {
		s.Unread("nic.tempC", "", "no network device exposes a hwmon temperature")
	}
}
