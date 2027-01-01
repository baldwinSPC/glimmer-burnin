// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The seam between memory-bw's own key names and the canonical ones a threshold
// is written against.
//
// IT LIVES HERE, not in runners/memory-bw/, and not by preference: `go build`
// refuses a package directory holding C++ sources unless cgo is in use, so a
// Go file beside memory_bw.cc breaks the build of the whole module. That is the
// same reason cxxtests_test.go lives here. It is also why memory-bw had no
// parser test at all until the peer matrix landed (issue #161) — which is how
// three of its keys reached main unregistered, see
// TestTheMaxKeysAreRegisteredOrKnownNotToBe.
//
// The runner spells its units "gbs". Normalisation alone would turn that into
// "Gbs" — gigaBITS — for figures that are gigaBYTES, so every bandwidth key
// goes through the alias table. That is the mistake this file exists to keep
// caught: a silently wrong unit is worse than an unknown name, because it
// compares.

func TestPeerMatrixKeysReachTheCanonicalNames(t *testing.T) {
	out := strings.Join([]string{
		"h2d_bandwidth_gbs=52.10",
		"d2h_bandwidth_gbs=51.80",
		"d2d_bandwidth_gbs=1400.00",
		"peer_read_bandwidth_gbs=210.40",
		"peer_write_bandwidth_gbs=208.90",
		"managed_memory_bandwidth_gbs=163.40",
		"managed_triad_status=error",
	}, "\n")

	res := runner.Parse("memory-bw", out, 0)

	for raw, want := range map[string]string{
		"peer_read_bandwidth_gbs":      "peerReadBandwidthGBs",
		"peer_write_bandwidth_gbs":     "peerWriteBandwidthGBs",
		"managed_memory_bandwidth_gbs": "managedMemoryBandwidthGBs",
	} {
		if _, leaked := res.Metrics[raw]; leaked {
			t.Errorf("%q reached the result un-aliased", raw)
		}
		if _, ok := res.Metrics[want]; !ok {
			t.Errorf("%q did not become %q: %v", raw, want, res.Metrics)
		}
	}

	for name := range res.Metrics {
		if _, known := contract.Lookup(name); !known {
			t.Errorf("%q is not in the registry — a threshold on it can never be evaluated", name)
		}
		if err := contract.ValidateMetricName(name); err != nil {
			t.Errorf("%q breaks the name grammar: %v", name, err)
		}
	}
}

// TestASingleGPUNodeDeclaresThePeerMatrixUnmeasurable is the behaviour that
// makes this safe to ship to a fleet of DGX Sparks.
//
// A Spark has one accelerator, so there is no peer and no measurement to take.
// The runner emits `n/a`, which pkg/runner routes to Unmeasurable rather than
// Metrics — so a gate with applicability RequiredIfMeasurable is reported NOT
// EVALUATED instead of failing, and the three device-local figures the run DID
// measure still arrive.
//
// Omitting the keys instead would make such a gate fail closed and condemn
// every single-GPU node in the fleet; exiting 2 for the whole test would throw
// away the device-local measurements, which on a Spark are the entire value of
// the kind.
func TestASingleGPUNodeDeclaresThePeerMatrixUnmeasurable(t *testing.T) {
	out := strings.Join([]string{
		"h2d_bandwidth_gbs=52.10",
		"d2h_bandwidth_gbs=51.80",
		"d2d_bandwidth_gbs=1400.00",
		"peer_read_bandwidth_gbs=n/a",
		"peerReadBandwidthMaxGBs=n/a",
		"peer_write_bandwidth_gbs=n/a",
		"peerWriteBandwidthMaxGBs=n/a",
	}, "\n")

	res := runner.Parse("memory-bw", out, 0)

	for _, name := range []string{"peerReadBandwidthGBs", "peerWriteBandwidthGBs"} {
		if _, measured := res.Metrics[name]; measured {
			t.Errorf("%q arrived as a MEASUREMENT on a single-GPU node; n/a must not become a number", name)
		}
		if !res.Unmeasurable[name] {
			t.Errorf("%q was not declared unmeasurable: %v", name, res.Unmeasurable)
		}
	}

	// And the run still reports what it did measure.
	if _, ok := res.Metrics["hostToDeviceBandwidthGBs"]; !ok {
		t.Error("the device-local figures were lost — a Spark would get no memory-bw coverage at all")
	}
}

func TestPerGPUMemoryBandwidthKeysAreRegisteredEvidence(t *testing.T) {
	out := strings.Join([]string{
		"h2d_bandwidth_gbs=55.10",
		"hostToDeviceBandwidthMaxGBs=55.40",
		"hostToDeviceBandwidthGBsByDevice=0:55.10,1:55.20,2:55.30,3:55.40",
		"d2h_bandwidth_gbs=54.80",
		"deviceToHostBandwidthMaxGBs=55.10",
		"deviceToHostBandwidthGBsByDevice=0:54.80,1:54.90,2:55.00,3:55.10",
		"d2d_bandwidth_gbs=3498.50",
		"deviceToDeviceBandwidthMaxGBs=3510.20",
		"deviceToDeviceBandwidthGBsByDevice=0:3510.20,1:3498.50,2:3505.10,3:3501.00",
		"peer_read_bandwidth_gbs=275.80",
		"peerReadBandwidthMaxGBs=276.36",
		"peerReadBandwidthGBsByDevice=0:276.10,1:275.80,2:276.00,3:275.95",
		"peer_write_bandwidth_gbs=274.50",
		"peerWriteBandwidthMaxGBs=275.20",
		"peerWriteBandwidthGBsByDevice=0:274.90,1:274.50,2:274.80,3:274.75",
		"MEMORY_BW_PASS",
	}, "\n")

	res := runner.Parse("memory-bw", out, 0)
	if len(res.InvalidNames) > 0 {
		t.Fatalf("unexpected invalid names: %v", res.InvalidNames)
	}

	want := map[string]string{
		"hostToDeviceBandwidthGBsByDevice":   "0:55.10,1:55.20,2:55.30,3:55.40",
		"deviceToHostBandwidthGBsByDevice":   "0:54.80,1:54.90,2:55.00,3:55.10",
		"deviceToDeviceBandwidthGBsByDevice": "0:3510.20,1:3498.50,2:3505.10,3:3501.00",
		"peerReadBandwidthGBsByDevice":       "0:276.10,1:275.80,2:276.00,3:275.95",
		"peerWriteBandwidthGBsByDevice":      "0:274.90,1:274.50,2:274.80,3:274.75",
	}
	for name, val := range want {
		if got := res.Metrics[name]; got != val {
			t.Errorf("%s = %q, want %q", name, got, val)
		}
		m, ok := contract.Lookup(name)
		if !ok {
			t.Errorf("%q is not registered in pkg/contract", name)
			continue
		}
		if m.Unit != contract.UnitNone {
			t.Errorf("%q unit = %q, want UnitNone (comma-joined per-device GB/s pairs)", name, m.Unit)
		}
		if m.ThresholdUse != contract.ThresholdUseEvidence {
			t.Errorf("%q ThresholdUse = %q, want Evidence", name, m.ThresholdUse)
		}
		if contract.SafeToThresholdOn(name) {
			t.Errorf("%q must not be SafeToThresholdOn", name)
		}
	}

	// Single-GPU node declares peer per-GPU keys unmeasurable rather than inventing values.
	single := runner.Parse("memory-bw", strings.Join([]string{
		"h2d_bandwidth_gbs=59.11",
		"hostToDeviceBandwidthGBsByDevice=0:59.11",
		"peer_read_bandwidth_gbs=n/a",
		"peerReadBandwidthMaxGBs=n/a",
		"peerReadBandwidthGBsByDevice=n/a",
		"peer_write_bandwidth_gbs=n/a",
		"peerWriteBandwidthMaxGBs=n/a",
		"peerWriteBandwidthGBsByDevice=n/a",
		"MEMORY_BW_PASS",
	}, "\n"), 0)
	for _, name := range []string{"peerReadBandwidthGBsByDevice", "peerWriteBandwidthGBsByDevice"} {
		if _, measured := single.Metrics[name]; measured {
			t.Errorf("%q arrived in Metrics on single-GPU node; n/a must stay unmeasurable", name)
		}
		if !single.Unmeasurable[name] {
			t.Errorf("%q not recorded in Unmeasurable: %v", name, single.Unmeasurable)
		}
		if !contract.MayBeUnmeasurable(name) {
			t.Errorf("%q should declare MayBeUnmeasurable=true", name)
		}
	}

	// A two-GPU node measures its one peer link (the node-level figures stand)
	// but cannot attribute it to either GPU, so only the per-GPU keys are n/a.
	pair := runner.Parse("memory-bw", strings.Join([]string{
		"peer_read_bandwidth_gbs=53.10",
		"peerReadBandwidthMaxGBs=53.40",
		"peerReadBandwidthGBsByDevice=n/a",
		"peer_write_bandwidth_gbs=52.90",
		"peerWriteBandwidthMaxGBs=53.20",
		"peerWriteBandwidthGBsByDevice=n/a",
		"MEMORY_BW_PASS",
	}, "\n"), 0)
	for name, val := range map[string]string{"peerReadBandwidthGBs": "53.10", "peerWriteBandwidthGBs": "52.90"} {
		if got := pair.Metrics[name]; got != val {
			t.Errorf("two-GPU node: %s = %q, want %q", name, got, val)
		}
	}
	for _, name := range []string{"peerReadBandwidthGBsByDevice", "peerWriteBandwidthGBsByDevice"} {
		if !pair.Unmeasurable[name] {
			t.Errorf("two-GPU node: %q not recorded in Unmeasurable: %v", name, pair.Unmeasurable)
		}
	}
}

// TestTheROCmPeerMatrixReachesTheCanonicalNames covers memory-bw-rocm's
// all-pairs matrix (#667): the worst cells land on the same names the NVIDIA
// runner fills, the new evidence keys are registered, and the per-cell lines
// (which carry no '=') never become metrics.
//
// The output is shaped after memory_bw_rocm.cc's printf calls, not captured on
// hardware: no multi-GPU Instinct node has run it yet.
func TestTheROCmPeerMatrixReachesTheCanonicalNames(t *testing.T) {
	out := strings.Join([]string{
		"peer device 0 (0000:05:00.0): xgmi hive 1234605616436508552, xgmi device 2",
		"peer device 1 (0000:15:00.0): xgmi hive 1234605616436508552, xgmi device 3",
		"peer cell 0->1 [hive 1234605616436508552, xgmi 2->3]: link xgmi, 1 hops, read 48.10-49.00 GB/s, write 47.90-48.80 GB/s, latency 9.8 us, floor 32.00 GB/s (predicted)",
		"peer cell 1->0 [hive 1234605616436508552, xgmi 3->2]: link xgmi, 1 hops, read 48.30-49.10 GB/s, write 48.00-48.70 GB/s, latency 10.1 us, floor 32.00 GB/s (predicted)",
		"peer_read_bandwidth_gbs=48.10",
		"peerReadBandwidthMaxGBs=49.10",
		"peer_write_bandwidth_gbs=47.90",
		"peerWriteBandwidthMaxGBs=48.80",
		"peerLatencyMaxUs=10.10",
		"peer_pairs=2",
		"peer_pairs_reachable=2",
		"peerLinkFloorGBs=32.00",
		"peer_link_floor_provenance=predicted",
		"peerLinksBelowFloor=0",
		"xgmiLinksUnjudged=0",
	}, "\n")

	res := runner.Parse("memory-bw", out, 0)

	for name, want := range map[string]string{
		"peerReadBandwidthGBs":  "48.10",
		"peerWriteBandwidthGBs": "47.90",
		"peerLatencyMaxUs":      "10.10",
		"peerLinkFloorGBs":      "32.00",
		"peerLinksBelowFloor":   "0",
		"xgmiLinksUnjudged":     "0",
	} {
		got, ok := res.Metrics[name]
		if !ok {
			t.Errorf("%q missing: %v", name, res.Metrics)
			continue
		}
		if got != want {
			t.Errorf("%q = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"peerLatencyMaxUs", "peerLinkFloorGBs", "peerLinksBelowFloor", "xgmiLinksUnjudged"} {
		m, known := contract.Lookup(name)
		if !known {
			t.Errorf("%q is emitted by memory-bw-rocm and must be registered", name)
			continue
		}
		if m.ThresholdUse != contract.ThresholdUseEvidence {
			t.Errorf("%q is evidence: the runner itself applies the floor", name)
		}
	}
	for name := range res.Metrics {
		if strings.Contains(name, "cell") || strings.Contains(name, "->") || strings.Contains(strings.ToLower(name), "hive") ||
			(strings.Contains(strings.ToLower(name), "xgmi") && name != "xgmiLinksUnjudged") {
			t.Errorf("a per-cell or topology evidence line became metric %q", name)
		}
	}
}

// TestAROCmNodeWithNoPeerAccessDeclaresTheMatrixUnmeasurable: two devices
// with no pair able to enable peer access is the same declaration as one
// device, not an omission that would fail a RequiredIfMeasurable gate closed.
func TestAROCmNodeWithNoPeerAccessDeclaresTheMatrixUnmeasurable(t *testing.T) {
	out := strings.Join([]string{
		"peer cell 0->1: link pcie, 2 hops: peer access unavailable, not measured",
		"peer cell 1->0: link pcie, 2 hops: peer access unavailable, not measured",
		"peer_read_bandwidth_gbs=n/a",
		"peerReadBandwidthMaxGBs=n/a",
		"peer_write_bandwidth_gbs=n/a",
		"peerWriteBandwidthMaxGBs=n/a",
		"peerLatencyMaxUs=n/a",
		"peerLinkFloorGBs=n/a",
		"peer topology: xgmi topology not exposed on any device; links identified by HIP ordinal and judged by the runtime link type only",
		"xgmiLinksUnjudged=n/a",
	}, "\n")
	res := runner.Parse("memory-bw", out, 0)
	for _, name := range []string{"peerReadBandwidthGBs", "peerWriteBandwidthGBs", "peerLatencyMaxUs", "peerLinkFloorGBs", "xgmiLinksUnjudged"} {
		if _, measured := res.Metrics[name]; measured {
			t.Errorf("%q arrived as a measurement with no peer access", name)
		}
		if !res.Unmeasurable[name] {
			t.Errorf("%q was not declared unmeasurable: %v", name, res.Unmeasurable)
		}
	}
}

// TestTheMaxKeysAreRegisteredOrKnownNotToBe records a pre-existing gap rather
// than quietly widening it.
//
// The three original *MaxGBs evidence keys reached main unregistered and
// unaliased, because this runner had no parser test. The peer matrix's two are
// registered. This asserts the four peer keys are known to the registry and
// names the older three as the outstanding item, so the gap is visible instead
// of being inferred from an absence.
func TestTheMaxKeysAreRegisteredOrKnownNotToBe(t *testing.T) {
	for _, name := range []string{"peerReadBandwidthMaxGBs", "peerWriteBandwidthMaxGBs"} {
		if _, known := contract.Lookup(name); !known {
			t.Errorf("%q should be registered: it is emitted by this runner", name)
		}
	}

	// Not asserted as registered — they are not, and that is issue-tracked
	// rather than fixed here, because renaming or registering them changes what
	// a stored result means for anyone already reading them.
	for _, name := range []string{
		"hostToDeviceBandwidthMaxGBs", "deviceToHostBandwidthMaxGBs", "deviceToDeviceBandwidthMaxGBs",
	} {
		if _, known := contract.Lookup(name); known {
			t.Errorf("%q is now registered — good, but this test still describes it as the "+
				"outstanding gap. Update the comment and drop it from this list.", name)
		}
	}
}
