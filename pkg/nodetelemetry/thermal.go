package nodetelemetry

import (
	"context"
	"path/filepath"
	"strconv"
)

func init() {
	RegisterField(Field{Name: "thermal.zoneTempC", Source: "thermal", Instance: "zone", Kind: Gauge,
		Fold: FoldMax, Metric: "nodeThermalZoneTempC",
		Help: "/sys/class/thermal/thermal_zoneN/temp, keyed <type>-N"})
	RegisterCollector(thermalCollector{})
}

type thermalCollector struct{}

func (thermalCollector) Name() string { return "thermal" }

func (thermalCollector) Collect(_ context.Context, env Env, s *Sample) {
	zones, _ := filepath.Glob(filepath.Join(env.Sysfs(), "class", "thermal", "thermal_zone[0-9]*"))
	sortNumeric(zones)
	if len(zones) == 0 {
		s.Unread("thermal.zoneTempC", "", "no thermal zone on this node")
		return
	}
	for _, z := range zones {
		typ := readString(filepath.Join(z, "type"))
		if typ == "" {
			typ = "zone"
		}
		id := typ + "-" + strconv.Itoa(numericSuffix(filepath.Base(z)))
		p := filepath.Join(z, "temp")
		v, err := readInt(p)
		if err != nil {
			s.Unread("thermal.zoneTempC", id, why(p, err))
			continue
		}
		s.Set("thermal.zoneTempC", id, float64(v)/1000)
	}
}
