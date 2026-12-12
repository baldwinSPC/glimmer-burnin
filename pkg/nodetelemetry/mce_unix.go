//go:build unix

// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package nodetelemetry

import (
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
)

func statPath(p string) (os.FileInfo, error) { return os.Stat(p) }

// rawKmsg reads /dev/kmsg through a raw non-blocking descriptor: an *os.File
// would park a read on the poller until a record arrived, and a collector must
// return within the sampling interval.
type rawKmsg struct {
	fd      int
	pending string
}

// openKmsg opens path and positions it at the tail, so nothing logged before
// the sampler started counts. A kernel that refuses the seek is an error, not
// a read from the start: that would count the node's whole history.
func openKmsg(path string) (kmsgReader, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if _, err := syscall.Seek(fd, 0, io.SeekEnd); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	return &rawKmsg{fd: fd}, nil
}

// maxDrainReads bounds one drain, as kmsg_watch.h does, so a path that never
// returns EAGAIN or EOF cannot hold the sampler.
const maxDrainReads = 100000

func (k *rawKmsg) Drain(visit func(string)) (bool, error) {
	buf := make([]byte, 16384)
	dropped := false
	for i := 0; i < maxDrainReads; i++ {
		n, err := syscall.Read(k.fd, buf)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EAGAIN):
			return dropped, nil
		case errors.Is(err, syscall.EPIPE):
			dropped = true // overwritten before read; the fd has moved on
			continue
		case err != nil:
			return dropped, err
		case n == 0:
			return dropped, nil // EOF: a regular file (a fixture)
		}
		k.pending += string(buf[:n])
		for {
			nl := strings.IndexByte(k.pending, '\n')
			if nl < 0 {
				break
			}
			rec := k.pending[:nl]
			k.pending = k.pending[nl+1:]
			if rec == "" || rec[0] == ' ' || rec[0] == '\t' {
				continue // a continuation line: the record's key=value dictionary
			}
			visit(kmsgMessage(rec))
		}
		if len(k.pending) > 64*1024 {
			return true, errors.New("no record boundary in 64 KiB")
		}
	}
	return true, errors.New("drain did not reach the end of the log")
}

func (k *rawKmsg) Close() error { return syscall.Close(k.fd) }
