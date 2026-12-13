// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"

	"github.com/baldwinSPC/glimmer-burnin/internal/fabriccounters"
)

// The fabric source (#948): every ACTIVE RDMA port's error, congestion and
// FEC counters and its module DOM, read by internal/fabriccounters — the same
// reader every fabric runner carries. The runners' own before/after deltas
// stay the per-test verdict on the ports they exercised; this is the node's
// time base under any load, so a combined or thermal-cycling soak can see a
// rail's errors and an optic's temperature beside everything else.
//
// Two fields fold into the verdict: the error counters' increase and the
// hottest optic. The rest are series-only evidence.
func init() {
	folds := map[string]struct {
		fold   Fold
		metric string
	}{
		"fabric.errors":     {FoldIncrease, "nodeFabricErrors"},
		"fabric.opticTempC": {FoldMax, "nodeFabricOpticTempC"},
	}
	for _, f := range fabriccounters.FabricTelemetryFields() {
		fld := Field{Name: f.Name, Source: "fabric", Instance: f.Instance, Kind: Kind(f.Kind), Help: f.Help}
		if fo, ok := folds[f.Name]; ok {
			fld.Fold, fld.Metric = fo.fold, fo.metric
		}
		RegisterField(fld)
	}
	RegisterCollector(fabricCollector{})
}

type fabricCollector struct{}

func (fabricCollector) Name() string { return "fabric" }

func (fabricCollector) Collect(_ context.Context, env Env, s *Sample) {
	// FabricCollect reports a field with id "" only when the node has no
	// ACTIVE RDMA port at all: absent by design, not a failed read.
	fabriccounters.FabricCollect(env.Sysfs(), fabriccounters.FabricSystemEthtool(), s.Set, func(field, id, reason string) {
		if id == "" {
			s.Absent(field, id, reason)
			return
		}
		s.Unread(field, id, reason)
	})
}
