// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"strings"
	"time"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The heartbeat watchdog's vocabulary, shared by both dispatchers: the operator
// reads a running pod's log, `burnin run` reads a running container's stdout,
// and the two must agree on WHICH counter is a heartbeat and HOW LONG it may
// stand still, or one dispatcher would call a hang what the other lets run.

// DefaultHeartbeatTimeout is the bound when a test does not set one: sixty
// CUDA progress snapshots at their default 15-second interval.
const DefaultHeartbeatTimeout = 15 * time.Minute

// MinHeartbeatTimeout is the floor the CRD validates against, enforced in Go as
// well because neither dispatcher may assume admission ran (`burnin run` reads
// YAML no apiserver ever saw).
const MinHeartbeatTimeout = 60 * time.Second

// HeartbeatKeys are the progress counters, by their CANONICAL names: the
// parser camel-cases heartbeat_seq and snapshot_seq to these. heartbeatSeq is
// printed by the Go runners' shared helper, snapshotSeq by the CUDA soak
// engine on every progress snapshot.
var HeartbeatKeys = []string{"heartbeatSeq", "snapshotSeq"}

// HeartbeatTimeout resolves a test's watchdog bound; 0 means off.
func HeartbeatTimeout(spec *api.BurnInTestSpec) time.Duration {
	if spec.HeartbeatTimeoutSeconds == nil {
		return DefaultHeartbeatTimeout
	}
	v := *spec.HeartbeatTimeoutSeconds
	if v <= 0 {
		return 0
	}
	d := time.Duration(v) * time.Second
	if d < MinHeartbeatTimeout {
		// Rounded UP, never down: a bound shorter than a runner's own
		// heartbeat interval fires on a healthy execution.
		return MinHeartbeatTimeout
	}
	return d
}

// HeartbeatOf is the progress reading in a parsed set of metrics, and whether
// there is one. Every counter present goes into the one string, so any of them
// moving reads as progress.
func HeartbeatOf(metrics map[string]string) (string, bool) {
	var parts []string
	for _, k := range HeartbeatKeys {
		if v, ok := metrics[k]; ok {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, " "), len(parts) > 0
}

// HeartbeatLostCause leads the Error message either watchdog records.
const HeartbeatLostCause = "HeartbeatLost"
