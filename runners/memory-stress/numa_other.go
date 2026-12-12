// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !linux

package main

import "errors"

func bindThreadToNodeOS(numaNode) error { return errors.New("NUMA binding needs Linux") }
