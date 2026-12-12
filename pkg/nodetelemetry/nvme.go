package nodetelemetry

import (
	"context"
	"os"
	"path/filepath"
)

func init() {
	RegisterField(Field{Name: "nvme.compositeTempC", Source: "nvme", Instance: "nvme", Kind: Gauge,
		Fold: FoldMax, Metric: "nodeNvmeTempC",
		Help: "NVMe composite temperature from the nvme hwmon device (label Composite, else temp1); needs no CAP_SYS_ADMIN"})
	RegisterField(Field{Name: "nvme.tempAlarm", Source: "nvme", Instance: "nvme", Kind: Gauge,
		Fold: FoldMax, Metric: "nodeNvmeTempAlarm",
		Help: "nvme hwmon temp1_alarm: 1 while the controller's composite temperature warning is raised"})
	RegisterCollector(nvmeCollector{})
}

type nvmeCollector struct{}

func (nvmeCollector) Name() string { return "nvme" }

func (nvmeCollector) Collect(_ context.Context, env Env, s *Sample) {
	found := false
	for _, h := range hwmons(env.Sysfs()) {
		if h.name != "nvme" {
			continue
		}
		found = true
		id := h.parent
		if id == "" {
			id = filepath.Base(h.dir)
		}
		var pick *hwmonTemp
		ts := hwmonTemps(h.dir)
		for i := range ts {
			if ts[i].label == "Composite" || (ts[i].index == 1 && pick == nil) {
				pick = &ts[i]
			}
		}
		switch {
		case pick == nil:
			s.Unread("nvme.compositeTempC", id, h.dir+": no composite temperature sensor")
		case pick.err != nil:
			s.Unread("nvme.compositeTempC", id, why(h.dir, pick.err))
		default:
			s.Set("nvme.compositeTempC", id, pick.c)
		}
		p := filepath.Join(h.dir, "temp1_alarm")
		if v, err := readInt(p); err == nil {
			s.Set("nvme.tempAlarm", id, float64(v))
		} else {
			s.Unread("nvme.tempAlarm", id, why(p, err))
		}
	}
	if found {
		return
	}
	r := "no NVMe controller on this node"
	if ctrls, _ := os.ReadDir(filepath.Join(env.Sysfs(), "class", "nvme")); len(ctrls) > 0 {
		r = "NVMe controllers present but no nvme hwmon device (kernel built without CONFIG_NVME_HWMON)"
	}
	s.Unread("nvme.compositeTempC", "", r)
	s.Unread("nvme.tempAlarm", "", r)
}
