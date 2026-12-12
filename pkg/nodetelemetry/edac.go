package nodetelemetry

import (
	"context"
	"path/filepath"
	"strconv"
)

func init() {
	RegisterField(Field{Name: "edac.correctedErrors", Source: "edac", Instance: "mc", Kind: Counter,
		Fold: FoldIncrease, Metric: "nodeEdacCorrectedErrors",
		Help: "EDAC memory controller ce_count (/sys/devices/system/edac/mc/mcN)"})
	RegisterField(Field{Name: "edac.uncorrectedErrors", Source: "edac", Instance: "mc", Kind: Counter,
		Fold: FoldIncrease, Metric: "nodeEdacUncorrectedErrors",
		Help: "EDAC memory controller ue_count (/sys/devices/system/edac/mc/mcN)"})
	RegisterCollector(edacCollector{})
}

type edacCollector struct{}

func (edacCollector) Name() string { return "edac" }

func (edacCollector) Collect(_ context.Context, env Env, s *Sample) {
	mcs, _ := filepath.Glob(filepath.Join(env.Sysfs(), "devices", "system", "edac", "mc", "mc[0-9]*"))
	sortNumeric(mcs)
	if len(mcs) == 0 {
		const r = "no EDAC memory controller (no EDAC driver loaded for this platform)"
		s.Unread("edac.correctedErrors", "", r)
		s.Unread("edac.uncorrectedErrors", "", r)
		return
	}
	for _, mc := range mcs {
		id := strconv.Itoa(numericSuffix(filepath.Base(mc)))
		for field, file := range map[string]string{"edac.correctedErrors": "ce_count", "edac.uncorrectedErrors": "ue_count"} {
			p := filepath.Join(mc, file)
			if v, err := readInt(p); err == nil {
				s.Set(field, id, float64(v))
			} else {
				s.Unread(field, id, why(p, err))
			}
		}
	}
}
