// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// FuzzStampedEmittersKeepOneBoundedLine drives the stamped sanitize and
// flatten (hack/runnerlib) with arbitrary driver-supplied text. host-health is
// where flatten is used, on source details that end in remedy text, so the
// bound is checked here.
//
// For any input, the printed line must stay one line that the parser reads back
// as exactly the key it was printed under, within pkg/runner.MaxLineBytes, and
// a cut must never split a rune of valid input.
func FuzzStampedEmittersKeepOneBoundedLine(f *testing.F) {
	f.Add("plain")
	f.Add("line one\nINJECTED_SKIP: x\nother_key=1")
	f.Add("cr\rtab\tcrlf\r\n")
	f.Add(strings.Repeat("a", 299) + "—tail")
	f.Add(strings.Repeat("remedy — ", 1000))
	f.Add("\xff\xfe not utf-8")

	f.Fuzz(func(t *testing.T, in string) {
		for name, fn := range map[string]func(string) string{"sanitize": sanitize, "flatten": flatten} {
			got := fn(in)
			line := "source_detail=" + got + "\n"
			if len(line) > runner.MaxLineBytes {
				t.Fatalf("%s: line is %d bytes, over pkg/runner.MaxLineBytes (%d)", name, len(line), runner.MaxLineBytes)
			}
			if strings.ContainsAny(got, "\n\r") {
				t.Fatalf("%s(%q) kept a line break: %q", name, in, got)
			}
			if utf8.ValidString(in) && !utf8.ValidString(got) {
				t.Fatalf("%s cut a rune of valid input: %q", name, got)
			}
			res := runner.Parse("host-health", line, 0)
			if len(res.Metrics)+len(res.Unmeasurable) != 1 || res.Message != "" {
				t.Fatalf("%s(%q) printed more than one key: metrics %v, message %q", name, in, res.Metrics, res.Message)
			}
		}
	})
}

// The cut has to keep the head, and the long cap has to be long: host-health's
// details end with the remedy, which the 300-byte cap would drop.
func TestFlattenKeepsLongDetailsButStillCaps(t *testing.T) {
	detail := strings.Repeat("x", 1000) + " remedy: reseat the card"
	if got := flatten(detail); got != detail {
		t.Errorf("flatten cut a 1 KB detail: got %d bytes", len(got))
	}
	if got := sanitize(detail); len(got) > 303 {
		t.Errorf("sanitize kept %d bytes, want at most 300 plus the ellipsis", len(got))
	}
	huge := strings.Repeat("y", 1<<20)
	if got := flatten(huge); len(got) > maxFlatBytes+len("…") {
		t.Errorf("flatten kept %d bytes of a 1 MiB value; it must cap at %d", len(got), maxFlatBytes)
	}
}
