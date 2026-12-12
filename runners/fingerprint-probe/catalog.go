// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import "strings"

// unknownPart is reported, in a device's position, for an ID the hardware
// catalog does not hold or a field it does not know.
const unknownPart = "unknown"

// catalogKey turns IDs as sysfs reports them ("0x10DE", "0x2330") into the
// key form of zz_hwcatalog.go ("10de:2330").
func catalogKey(vendorID, deviceID string) string {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		return strings.TrimPrefix(s, "0x")
	}
	return norm(vendorID) + ":" + norm(deviceID)
}

// describe looks every device up in the hardware catalog. models and archs are
// parallel to devices; uncatalogued lists, once each and in order, the IDs the
// catalog does not hold.
func describe(devices []device) (models, archs, uncatalogued []string) {
	seen := map[string]bool{}
	for _, d := range devices {
		key := catalogKey(d.VendorID, d.DeviceID)
		part, ok := hwCatalog[key]
		if !ok {
			models = append(models, unknownPart)
			archs = append(archs, unknownPart)
			if !seen[key] {
				seen[key] = true
				uncatalogued = append(uncatalogued, key)
			}
			continue
		}
		models = append(models, part.model)
		arch := part.arch
		if arch == "" {
			arch = unknownPart
		}
		archs = append(archs, arch)
	}
	return models, archs, uncatalogued
}
