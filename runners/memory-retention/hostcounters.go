// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

// hostCounters holds the EDAC and kernel-log keys a memory runner reads around
// its load until the run's verdict is known.
//
// Those counters are only as good as the window they bracket. When a run ends
// in Error — the tool never started, the hold was interrupted, a SIGBUS nothing
// corroborates — the memory was not judged, and an edac_ue_delta=0 or
// xid_count=0 beside that Error reads as a measurement of a window that held no
// load (#1027). So on Error only the keys that say WHY a counter is missing
// are printed, never a count. The notes the EDAC probe wrote to the log still
// say what it saw.
//
// THIS FILE IS SHARED, byte for byte, by memory-stress and memory-retention
// (runners/sharedsource_test.go holds the copies together).
type hostCounters struct {
	keys, values []string
}

// hostCounterLabels are the keys that explain an absence; they are printed
// whatever the verdict.
var hostCounterLabels = map[string]bool{
	"edac_status":       true,
	"xid_source":        true,
	"xid_source_detail": true,
}

func (h *hostCounters) put(key, value string) {
	h.keys = append(h.keys, key)
	h.values = append(h.values, value)
}

// emit prints what was held, in the order it was put; with unjudged, only the
// labels.
func (h *hostCounters) emit(put func(key, value string), unjudged bool) {
	for i, k := range h.keys {
		if unjudged && !hostCounterLabels[k] {
			continue
		}
		put(k, h.values[i])
	}
}
