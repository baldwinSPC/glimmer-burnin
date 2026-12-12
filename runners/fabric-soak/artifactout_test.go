// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
)

func TestWriteArtifactPrintsOnlyOneClosedFence(t *testing.T) {
	good := "-----BEGIN BURNIN ARTIFACT fabric-counters.jsonl application/x-ndjson-----\n{\"w\":1}\n-----END BURNIN ARTIFACT fabric-counters.jsonl-----\n"
	for name, c := range map[string]struct {
		block string
		want  bool
	}{
		"closed":        {good, true},
		"empty":         {"", false},
		"unterminated":  {strings.TrimSuffix(good, "-----END BURNIN ARTIFACT fabric-counters.jsonl-----\n"), false},
		"doubled":       {good + good, false},
		"unfenced":      {"tx=1\n", false},
		"carriage":      {strings.Replace(good, "{", "\r{", 1), false},
		"fence in body": {strings.Replace(good, "{\"w\":1}", "-----BEGIN BURNIN ARTIFACT x y-----", 1), false},
	} {
		var b strings.Builder
		writeArtifact(&b, c.block)
		if got := b.String() != ""; got != c.want {
			t.Errorf("%s: printed %v, want %v", name, got, c.want)
		}
	}
}
