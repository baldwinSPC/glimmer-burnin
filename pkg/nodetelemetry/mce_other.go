//go:build !unix

// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"errors"
	"os"
)

func statPath(p string) (os.FileInfo, error) { return os.Stat(p) }

func openKmsg(string) (kmsgReader, error) {
	return nil, errors.New("/dev/kmsg is a Linux interface")
}
