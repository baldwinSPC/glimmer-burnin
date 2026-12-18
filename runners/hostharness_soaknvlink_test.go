// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The CUDA soaks (thermal-soak, gpu-burn, power-swing: soak_core.cuh) read
// NVLink health and the NVSwitch SXid class over their load window, as
// p2p-link-soak does (#679). A fatal SXid fails the run with
// sxid_fatal_count; the NVLink node figures reach the record for a profile to
// gate. The stand-in driver's NVLink entry points are p2p-link-soak's
// (nvlinkStandInSource, withNVLinkDriver).

// soakRunning is the stand-in runtime saying the load window has started.
const soakRunning = `^cudashim: ` + soakLoadLaunches + ` kernel launches issued`

// kmsgOnceLoaded appends the lines to the case's kernel log once the load runs.
func kmsgOnceLoaded(lines ...string) func(*caseDirs, *os.Process) {
	return afterOutput(soakRunning, time.Second, func(c *caseDirs, _ *os.Process) {
		for i, l := range lines {
			appendLine(filepath.Join(c.dir, "kmsg"), fmt.Sprintf("3,%d,1000,-;%s", i+1, l))
		}
	})
}

func soakNVLinkCases(marker string) []hostCase {
	nvlinkEnv := func(extra map[string]string) map[string]string {
		out := map[string]string{"LD_LIBRARY_PATH": "{dir}/lib", "DYLD_LIBRARY_PATH": "{dir}/lib",
			"CUDASHIM_LAUNCH_MARK": soakLoadLaunches}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	nodeKeys := []string{"nvlink_links_down", "nvlink_links_slowed", "nvlink_link_speed_min_mbs"}
	return []hostCase{
		{
			// A fatal SXid names a switch, not a device under test, so it is
			// not an xid_fatal_count; the fabric under the load is broken all
			// the same, and the run fails on it.
			id: caseFaultMidWindow, name: "a fatal NVSwitch SXid during the load",
			env:    nvlinkEnv(nil),
			setup:  withNVLinkDriver,
			during: kmsgOnceLoaded(fatalSXidLine),
			want:   []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: 1 fatal NVSwitch SXid`,
			positive: []string{"sxid_fatal_count"},
			check: func(res runner.Result) []string {
				return append(metricIs("sxidFatalEvents", "1")(res), metricIs("xidFatalEvents", "0")(res)...)
			},
		},
		{
			// A link lost under load reaches the record as a count, for a
			// profile's gate; the fatal SXid keeps the run from settling Pass.
			id: caseFaultMidWindow, name: "an NVLink goes down during the load",
			env:    nvlinkEnv(map[string]string{"FAKE_NVLINK_DOWN": "1"}),
			setup:  withNVLinkDriver,
			during: kmsgOnceLoaded(fatalSXidLine),
			want:   []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: 1 fatal NVSwitch SXid`,
			positive: []string{"nvlink_links_down"},
		},
		{
			// Blackwell's counters are the NVLink 5 fields, read per link.
			id: caseFaultMidWindow, name: "NVLink 5 field counters rise during the load",
			env:    nvlinkEnv(map[string]string{"FAKE_NVLINK_GEN": "5", "FAKE_NVLINK_ERROR_STEP": "2"}),
			setup:  withNVLinkDriver,
			during: kmsgOnceLoaded(fatalSXidLine),
			want:   []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: `,
			positive: []string{"nvlink_symbol_errors"},
			check:    metricIs("nvlinkLinksDown", "0"),
		},
		{
			// A device whose links cannot be read leaves every node figure
			// absent, so a gate on one fails closed.
			id: caseCounterUnreadable, name: "the NVLink state answers with an error",
			env:    nvlinkEnv(map[string]string{"FAKE_NVLINK": "unknown"}),
			setup:  withNVLinkDriver,
			during: kmsgOnceLoaded(fatalSXidLine),
			want:   []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: `,
			absent: nodeKeys,
		},
	}
}
