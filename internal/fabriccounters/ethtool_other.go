// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package fabriccounters

import "errors"

var errFabricNoEthtool = errors.New("ethtool ioctl unavailable off Linux")

type fabricIoctl struct{}

// Stats: there is no SIOCETHTOOL off Linux; ethtool figures are omitted.
func (fabricIoctl) Stats(string) (map[string]uint64, error) { return nil, errFabricNoEthtool }

// Module: likewise.
func (fabricIoctl) Module(string) ([]byte, error) { return nil, errFabricNoEthtool }
