// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

import "time"

// There is no AF_PACKET off Linux; the cabling metrics read n/a.
func captureLLDP(_ []string, _ time.Duration) (map[string]lldpNeighbor, error) {
	return nil, errNoRawSocket
}
