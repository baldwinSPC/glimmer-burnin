// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"errors"
	"net"
	"sync"
	"syscall"
	"time"
)

const etherTypeLLDP = 0x88cc

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// captureLLDP listens on each interface for one LLDP frame, at most timeout in
// all. It needs CAP_NET_RAW and asks for nothing more: when the socket is
// refused it returns errNoRawSocket, and an interface that does not exist or
// stays silent is simply absent from the result.
func captureLLDP(ifaces []string, timeout time.Duration) (map[string]lldpNeighbor, error) {
	deadline := time.Now().Add(timeout)
	var mu sync.Mutex
	seen := map[string]lldpNeighbor{}
	denied := false
	var wg sync.WaitGroup
	for _, name := range ifaces {
		ifc, err := net.InterfaceByName(name)
		if err != nil {
			logf("fingerprint-probe: LLDP: interface %s: %v", name, err)
			continue
		}
		fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW, int(htons(etherTypeLLDP)))
		if err != nil {
			if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
				denied = true
				break
			}
			logf("fingerprint-probe: LLDP: socket for %s: %v", name, err)
			continue
		}
		if err := syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: htons(etherTypeLLDP), Ifindex: ifc.Index}); err != nil {
			logf("fingerprint-probe: LLDP: bind %s: %v", name, err)
			_ = syscall.Close(fd) // the error being returned is the one that matters
			continue
		}
		tv := syscall.NsecToTimeval(int64(time.Second))
		_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
		wg.Add(1)
		go func(name string, fd int) {
			defer wg.Done()
			defer func() { _ = syscall.Close(fd) }() // a read-only socket
			buf := make([]byte, 2048)
			for time.Now().Before(deadline) {
				n, _, err := syscall.Recvfrom(fd, buf, 0)
				if err != nil {
					if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
						continue // the one-second tick; re-check the deadline
					}
					logf("fingerprint-probe: LLDP: read %s: %v", name, err)
					return
				}
				if nb, ok := parseLLDP(buf[:n]); ok {
					mu.Lock()
					seen[name] = nb
					mu.Unlock()
					return
				}
			}
		}(name, fd)
	}
	wg.Wait()
	if denied && len(seen) == 0 {
		return nil, errNoRawSocket
	}
	return seen, nil
}
