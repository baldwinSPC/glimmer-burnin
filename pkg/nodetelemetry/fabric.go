// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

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
	RegisterCollector(newFabricCollector(fabriccounters.FabricSystemEthtool(), time.Now))
}

// moduleRetry is how long the collector waits after a failed module EEPROM
// read before it asks that interface again (#1280). Some drivers log a kernel
// error on every refused read (mlx5: "query_mcia_reg failed"), and the sampler
// runs once a second: an hourly soak would add 3,600 driver errors per bad
// port, wrap the kernel ring host-health compares, and push a GPU's Xid line
// out of the node agent's last 256 records.
const moduleRetry = time.Minute

// fabricCollector reads the fabric through fabriccounters.FabricCollect, the
// same reader the runners carry, with a Module that remembers each
// interface's last failure. A readable module is read on every sample, and
// Stats on every sample for every port, as before.
type fabricCollector struct {
	et *moduleBackoff
}

func newFabricCollector(et fabriccounters.FabricEthtool, now func() time.Time) *fabricCollector {
	return &fabricCollector{et: &moduleBackoff{et: et, now: now, failed: map[string]moduleFailure{}}}
}

func (*fabricCollector) Name() string { return "fabric" }

var opticFields = map[string]bool{"fabric.opticTempC": true, "fabric.opticRxPowerMinDbm": true, "fabric.opticAlarms": true}

func (c *fabricCollector) Collect(_ context.Context, env Env, s *Sample) {
	sysfs := env.Sysfs()
	var netdev map[string]string
	// FabricCollect reports a field with id "" only when the node has no
	// ACTIVE RDMA port at all: absent by design, not a failed read.
	fabriccounters.FabricCollect(sysfs, c.et, s.Set, func(field, id, reason string) {
		if id == "" {
			s.Absent(field, id, reason)
			return
		}
		// FabricCollect's own reason for a missing optic lists three guesses;
		// when the kernel refused the read, name what it said instead.
		if opticFields[field] && strings.HasPrefix(reason, "module EEPROM not read") {
			if netdev == nil {
				netdev = fabricNetdevs(sysfs)
			}
			if f, ok := c.et.failure(netdev[id]); ok {
				reason = "module EEPROM not read: the kernel returned " + strconv.Quote(f.err.Error()) +
					"; the sampler asks this port again at most once a minute"
			}
		}
		s.Unread(field, id, reason)
	})
}

// fabricNetdevs maps each ACTIVE port's key to its netdev, resolved the way
// fabriccounters does: the port's own netdev, else the RDMA device's first.
func fabricNetdevs(sysfs string) map[string]string {
	out := map[string]string{}
	for _, p := range fabriccounters.DiscoverFabricPorts(sysfs) {
		nd := p.Netdev
		if nd == "" && p.Device != "" {
			if entries, err := os.ReadDir(filepath.Join(sysfs, "class", "infiniband", p.Device, "device", "net")); err == nil && len(entries) > 0 {
				nd = entries[0].Name() // ReadDir sorts by name
			}
		}
		out[p.Key()] = nd
	}
	return out
}

type moduleFailure struct {
	err error
	at  time.Time
}

// moduleBackoff wraps a FabricEthtool. Stats passes straight through. Module
// passes through unless the interface's last Module failed less than
// moduleRetry ago, when it returns that failure again without asking the
// kernel. A successful read forgets the failure.
type moduleBackoff struct {
	et  fabriccounters.FabricEthtool
	now func() time.Time

	mu     sync.Mutex
	failed map[string]moduleFailure
}

func (b *moduleBackoff) Stats(ifname string) (map[string]uint64, error) { return b.et.Stats(ifname) }

func (b *moduleBackoff) Module(ifname string) ([]byte, error) {
	now := b.now()
	b.mu.Lock()
	f, ok := b.failed[ifname]
	b.mu.Unlock()
	if ok && now.Sub(f.at) < moduleRetry {
		return nil, f.err
	}
	e, err := b.et.Module(ifname)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.failed[ifname] = moduleFailure{err: err, at: now}
	} else {
		delete(b.failed, ifname)
	}
	return e, err
}

func (b *moduleBackoff) failure(ifname string) (moduleFailure, bool) {
	if ifname == "" {
		return moduleFailure{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f, ok := b.failed[ifname]
	return f, ok
}
