//go:build linux

package main

import (
	"fmt"
	"syscall"
)

// devlinkExchange talks NETLINK_GENERIC with the standard library's syscall
// package. devlink is network-namespace aware, so a pod without hostNetwork
// sees only its own namespace (usually nothing).
func devlinkExchange(req []byte, dump bool) ([]byte, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_GENERIC)
	if err != nil {
		return nil, fmt.Errorf("%w: socket: %v", errNetlinkRefused, err)
	}
	defer func() { _ = syscall.Close(fd) }() // a read-only socket
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("%w: bind: %v", errNetlinkRefused, err)
	}
	// A kernel that never answers must not hang the runner.
	tv := syscall.Timeval{Sec: 3}
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
		return nil, err
	}
	if err := syscall.Sendto(fd, req, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("%w: send: %v", errNetlinkRefused, err)
	}
	var all []byte
	buf := make([]byte, 1<<16)
	for i := 0; i < 1024; i++ { // bounded: a dump is a handful of pages
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			return nil, err
		}
		chunk := buf[:n]
		all = append(all, chunk...)
		if nlComplete(chunk, dump) {
			return all, nil
		}
	}
	return nil, fmt.Errorf("devlink dump did not terminate")
}
