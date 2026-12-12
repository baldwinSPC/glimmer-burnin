// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// writeArtifact prints one fenced artifact block to stdout's writer, and only
// that: a block that does not open with a BEGIN fence, close with an END fence,
// carry exactly one of each, and stay free of carriage returns is refused with
// a note on stderr. The payload is not a key=value value, so it is not passed
// through sanitize; the fence is what keeps it off the metric scanner, and a
// second fence or a stray one inside the payload is what this refuses.
func writeArtifact(w io.Writer, block string) {
	if block == "" {
		return
	}
	if !strings.HasPrefix(block, "-----BEGIN BURNIN ARTIFACT ") || !strings.HasSuffix(block, "-----\n") ||
		strings.Count(block, "-----BEGIN BURNIN ARTIFACT") != 1 ||
		strings.Count(block, "-----END BURNIN ARTIFACT") != 1 ||
		!strings.Contains(block[strings.LastIndex(block[:len(block)-1], "\n")+1:], "-----END BURNIN ARTIFACT") ||
		strings.ContainsRune(block, '\r') {
		fmt.Fprintf(os.Stderr, "artifact: refusing a malformed artifact block (%d bytes)\n", len(block))
		return
	}
	_, _ = io.WriteString(w, block)
}
