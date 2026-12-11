// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"errors"
	"syscall"
	"unsafe"
)

const (
	siocEthtool     = 0x8946 // SIOCETHTOOL
	ethtoolGDrvinfo = 0x3    // ETHTOOL_GDRVINFO: read-only, no capability needed
)

// ethtoolDrvinfo mirrors struct ethtool_drvinfo from linux/ethtool.h.
type ethtoolDrvinfo struct {
	cmd         uint32
	driver      [32]byte
	version     [32]byte
	fwVersion   [32]byte
	busInfo     [32]byte
	eromVersion [32]byte
	reserved2   [12]byte
	nPrivFlags  uint32
	nStats      uint32
	testinfoLen uint32
	eedumpLen   uint32
	regdumpLen  uint32
}

// ifreq is struct ifreq with ifr_data: a 16-byte name, a pointer, and the
// rest of the union.
type ifreq struct {
	name [16]byte
	data unsafe.Pointer
	_    [16]byte
}

// readDrvinfo is `ethtool -i` for one interface: the kernel driver and the
// firmware version the driver reports. The ioctl resolves the name in the
// caller's network namespace, so from a pod without hostNetwork every host
// interface is ENODEV and reads as unknown.
func readDrvinfo(ifname string) (driver, firmware string, err error) {
	if len(ifname) >= 16 {
		return "", "", errors.New("interface name too long")
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = syscall.Close(fd) }() // an ioctl socket; nothing was written

	info := &ethtoolDrvinfo{cmd: ethtoolGDrvinfo}
	req := &ifreq{data: unsafe.Pointer(info)}
	copy(req.name[:], ifname)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), siocEthtool, uintptr(unsafe.Pointer(req))); errno != 0 {
		return "", "", errno
	}
	return cString(info.driver[:]), cString(info.fwVersion[:]), nil
}

func cString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
