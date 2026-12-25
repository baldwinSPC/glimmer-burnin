// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/internal/fabriccounters"
)

func TestFabricCollectorReadsActivePortsFromFakeSysfs(t *testing.T) {
	root := tree(t, map[string]string{
		"class/infiniband/mlx5_0/ports/1/state":                   "4: ACTIVE",
		"class/infiniband/mlx5_0/ports/1/counters/symbol_error":   "3",
		"class/infiniband/mlx5_0/ports/1/counters/link_downed":    "1",
		"class/infiniband/mlx5_0/ports/1/hw_counters/np_cnp_sent": "9",
		"class/infiniband/mlx5_1/ports/1/state":                   "1: DOWN",
		"class/infiniband/mlx5_1/ports/1/counters/symbol_error":   "99",
	})
	s := collect(t, newFabricCollector(fabriccounters.FabricSystemEthtool(), time.Now), root)
	wantValue(t, s, "fabric.errors[port=mlx5_0/1]", 4)
	wantValue(t, s, "fabric.cnpSent[port=mlx5_0/1]", 9)
	wantUnread(t, s, "fabric.ecnMarked[port=mlx5_0/1]", "no such counter")
	wantUnread(t, s, "fabric.opticTempC[port=mlx5_0/1]", "module EEPROM not read")
	if _, ok := s.Values["fabric.errors[port=mlx5_1/1]"]; ok {
		t.Error("a DOWN port was sampled")
	}

	none := collect(t, newFabricCollector(fabriccounters.FabricSystemEthtool(), time.Now), tree(t, map[string]string{"class/net/lo/mtu": "65536"}))
	wantAbsent(t, none, "fabric.errors", "no ACTIVE RDMA port")
}
