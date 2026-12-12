// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

import "errors"

// There is no SIOCETHTOOL off Linux; Ethernet NIC firmware reads unknown.
func readDrvinfo(string) (driver, firmware string, err error) {
	return "", "", errors.New("ethtool ioctl is Linux-only")
}
