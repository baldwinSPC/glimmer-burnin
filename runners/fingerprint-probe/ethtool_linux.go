// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// The SIOCETHTOOL ioctl, through the standard library's syscall package.
// Constants are from include/uapi/linux/ethtool.h and sockios.h.
const (
	siocEthtool        = 0x8946
	ethtoolGSSetInfo   = 0x37
	ethtoolGStrings    = 0x1b
	ethtoolGStats      = 0x1d
	ethtoolGModuleInfo = 0x42
	ethtoolGModuleEEP  = 0x43
	ethSSStats         = 1
	ethGStringLen      = 32
	maxStats           = 1 << 16
	maxModuleLen       = 640 // ETH_MODULE_SFF_8636_MAX_LEN
)

var nativeOrder = binary.NativeEndian

// ifreq is struct ifreq with the data pointer in the union (40 bytes on 64-bit).
type ifreq struct {
	name [16]byte
	data unsafe.Pointer
	_    [16]byte
}

func ethtoolCall(fd int, iface string, buf []byte) error {
	var ifr ifreq
	copy(ifr.name[:15], iface)
	ifr.data = unsafe.Pointer(&buf[0])                                                                     //nolint:gosec // G103: SIOCETHTOOL ioctl ABI
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), siocEthtool, uintptr(unsafe.Pointer(&ifr))) //nolint:gosec // G103: SIOCETHTOOL ioctl ABI
	if e != 0 {
		return e
	}
	return nil
}

func withSocket(f func(fd int) error) error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }() // an ioctl socket; nothing was written
	return f(fd)
}

// readEthtoolStats returns the driver's named statistics: ETHTOOL_GSSET_INFO for
// the count, ETHTOOL_GSTRINGS for the names, ETHTOOL_GSTATS for the values. All
// three are allowed to an unprivileged caller (net/ethtool/ioctl.c).
func readEthtoolStats(iface string) (map[string]uint64, error) {
	out := map[string]uint64{}
	err := withSocket(func(fd int) error {
		info := make([]byte, 20)
		nativeOrder.PutUint32(info[0:], ethtoolGSSetInfo)
		nativeOrder.PutUint64(info[8:], 1<<ethSSStats)
		if err := ethtoolCall(fd, iface, info); err != nil {
			return err
		}
		if nativeOrder.Uint64(info[8:])&(1<<ethSSStats) == 0 {
			return fmt.Errorf("no statistics string set")
		}
		n := int(nativeOrder.Uint32(info[16:]))
		if n <= 0 || n > maxStats {
			return fmt.Errorf("implausible statistics count %d", n)
		}
		strs := make([]byte, 12+n*ethGStringLen)
		nativeOrder.PutUint32(strs[0:], ethtoolGStrings)
		nativeOrder.PutUint32(strs[4:], ethSSStats)
		nativeOrder.PutUint32(strs[8:], uint32(n))
		if err := ethtoolCall(fd, iface, strs); err != nil {
			return err
		}
		vals := make([]byte, 8+n*8)
		nativeOrder.PutUint32(vals[0:], ethtoolGStats)
		nativeOrder.PutUint32(vals[4:], uint32(n))
		if err := ethtoolCall(fd, iface, vals); err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			name := strs[12+i*ethGStringLen : 12+(i+1)*ethGStringLen]
			for j, c := range name {
				if c == 0 {
					name = name[:j]
					break
				}
			}
			out[string(name)] = nativeOrder.Uint64(vals[8+i*8:])
		}
		return nil
	})
	return out, err
}

// readEthtoolModule returns the module EEPROM as the kernel's flat window.
// ETHTOOL_GMODULEINFO and ETHTOOL_GMODULEEEPROM are NOT on the kernel's list of
// commands open to anyone, so without CAP_NET_ADMIN this is EPERM and the optic
// metrics are n/a.
func readEthtoolModule(iface string) (typ uint32, eeprom []byte, err error) {
	err = withSocket(func(fd int) error {
		info := make([]byte, 44)
		nativeOrder.PutUint32(info[0:], ethtoolGModuleInfo)
		if err := ethtoolCall(fd, iface, info); err != nil {
			return err
		}
		typ = nativeOrder.Uint32(info[4:])
		n := int(nativeOrder.Uint32(info[8:]))
		if n <= 0 {
			return fmt.Errorf("module reports no EEPROM")
		}
		if n > maxModuleLen {
			n = maxModuleLen
		}
		buf := make([]byte, 16+n)
		nativeOrder.PutUint32(buf[0:], ethtoolGModuleEEP)
		nativeOrder.PutUint32(buf[8:], 0)
		nativeOrder.PutUint32(buf[12:], uint32(n))
		if err := ethtoolCall(fd, iface, buf); err != nil {
			return err
		}
		eeprom = buf[16:]
		return nil
	})
	return
}

// ETHTOOL_GDRVINFO: read-only, no capability needed (#681).
const ethtoolGDrvinfo = 0x3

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
	// G103: SIOCETHTOOL takes a pointer to an ifreq whose data field points at
	// the ethtool command; the kernel ABI has no form without unsafe.Pointer.
	// Both structs are Go-allocated and live for the whole call.
	req := &ifreq{data: unsafe.Pointer(info)} //nolint:gosec // G103: ioctl ABI, see above
	copy(req.name[:], ifname)
	//nolint:gosec // G103: ioctl ABI, see above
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
