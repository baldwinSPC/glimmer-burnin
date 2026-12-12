// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

// There is no SIOCETHTOOL off Linux; the FEC and optic metrics read n/a.
func readEthtoolStats(string) (map[string]uint64, error) { return nil, errNoEthtool }

func readEthtoolModule(string) (uint32, []byte, error) { return 0, nil, errNoEthtool }

// Ethernet NIC firmware reads unknown off Linux.
func readDrvinfo(string) (driver, firmware string, err error) {
	return "", "", errNoEthtool
}
