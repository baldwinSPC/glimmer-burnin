// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"reflect"
	"testing"
)

// On Error only the labels that explain an absence are printed; otherwise
// everything, in the order it was put.
func TestHostCountersWithholdCountsOnAnUnjudgedRun(t *testing.T) {
	var h hostCounters
	for _, kv := range [][2]string{
		{"xid_source", "kmsg"}, {"xid_count", "0"}, {"kernel_hw_errors", "0"},
		{"edac_status", "ok"}, {"edac_ue_delta", "0"}, {"dimm_uncorrected_delta", "n/a"},
	} {
		h.put(kv[0], kv[1])
	}
	collect := func(unjudged bool) []string {
		var got []string
		h.emit(func(k, v string) { got = append(got, k+"="+v) }, unjudged)
		return got
	}
	if got, want := collect(true), []string{"xid_source=kmsg", "edac_status=ok"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unjudged: %v, want only the labels %v", got, want)
	}
	if got := collect(false); len(got) != 6 || got[1] != "xid_count=0" || got[5] != "dimm_uncorrected_delta=n/a" {
		t.Errorf("judged: %v, want every key in order", got)
	}
}
