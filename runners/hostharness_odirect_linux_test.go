// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"bytes"
	"fmt"
	"path/filepath"
	"syscall"
)

// oDirectIOBytes is what the probe writes and reads back: gpudirect-storage's
// GDS_IO_KB in the harness.
const oDirectIOBytes = 64 << 10

// probeODirect does in dir what gpudirect-storage does with its test file:
// an O_CREAT|O_EXCL|O_DIRECT open, an aligned write at offset 0 and a read
// back of the same bytes. Any refusal is returned; the probe file is removed.
func probeODirect(dir string) error {
	file := filepath.Join(dir, ".glimmer-odirect-probe")
	fd, err := syscall.Open(file, syscall.O_CREAT|syscall.O_EXCL|syscall.O_RDWR|syscall.O_DIRECT|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("O_DIRECT open: %w", err)
	}
	defer func() {
		_ = syscall.Close(fd)
		_ = syscall.Unlink(file)
	}()
	// An anonymous mapping is page-aligned, as the runner's buffers are.
	buf, err := syscall.Mmap(-1, 0, 2*oDirectIOBytes, syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return fmt.Errorf("mapping the probe buffer: %w", err)
	}
	defer func() { _ = syscall.Munmap(buf) }()
	w, r := buf[:oDirectIOBytes], buf[oDirectIOBytes:]
	for i := range w {
		w[i] = byte(i*7 + 1)
	}
	if n, err := syscall.Pwrite(fd, w, 0); err != nil || n != len(w) {
		return fmt.Errorf("O_DIRECT write of %d bytes at offset 0: wrote %d: %v", len(w), n, err)
	}
	if n, err := syscall.Pread(fd, r, 0); err != nil || n != len(r) {
		return fmt.Errorf("O_DIRECT read of %d bytes at offset 0: read %d: %v", len(r), n, err)
	}
	if !bytes.Equal(w, r) {
		return fmt.Errorf("O_DIRECT read-back differs from what was written")
	}
	return nil
}
