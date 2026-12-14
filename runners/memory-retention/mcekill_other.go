// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

import "errors"

// optOutOfEarlyMCEKill: the machine-check kill policy is a Linux prctl.
func optOutOfEarlyMCEKill() error { return errors.New("the machine-check kill policy needs Linux") }
