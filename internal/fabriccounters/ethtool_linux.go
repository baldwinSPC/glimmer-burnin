// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build linux

package fabriccounters

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"
)

// SIOCETHTOOL through the standard library's syscall package, so the runners'
// GOPROXY=off image builds need nothing new. Constants are from
// include/uapi/linux/ethtool.h and sockios.h; the same calls fingerprint-probe
// makes (#725).
const (
	fabricSiocEthtool  = 0x8946
	fabricGSSetInfo    = 0x37
	fabricGStrings     = 0x1b
	fabricGStats       = 0x1d
	fabricGModuleInfo  = 0x42
	fabricGModuleEEP   = 0x43
	fabricSSStats      = 1
	fabricGStringLen   = 32
	fabricMaxStats     = 1 << 16
	fabricMaxModuleLen = 640 // ETH_MODULE_SFF_8636_MAX_LEN
)

var fabricOrder = binary.NativeEndian

// fabricIfreq is struct ifreq with the data pointer in the union.
type fabricIfreq struct {
	name [16]byte
	data unsafe.Pointer
	_    [16]byte
}

type fabricIoctl struct{}

func fabricEthtoolCall(fd int, iface string, buf []byte) error {
	if len(iface) >= 16 {
		return fmt.Errorf("interface name %q too long", iface)
	}
	var ifr fabricIfreq
	copy(ifr.name[:15], iface)
	// G103: SIOCETHTOOL takes an ifreq whose data field points at the ethtool
	// command; the kernel ABI has no form without unsafe.Pointer. Both are
	// Go-allocated and live for the whole call.
	ifr.data = unsafe.Pointer(&buf[0])                                                                           //nolint:gosec // G103: ioctl ABI
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), fabricSiocEthtool, uintptr(unsafe.Pointer(&ifr))) //nolint:gosec // G103: ioctl ABI
	if e != 0 {
		return e
	}
	return nil
}

func fabricWithSocket(f func(fd int) error) error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }() // an ioctl socket; nothing was written
	return f(fd)
}

// Stats is ETHTOOL_GSSET_INFO, GSTRINGS and GSTATS: open to any caller.
func (fabricIoctl) Stats(iface string) (map[string]uint64, error) {
	out := map[string]uint64{}
	err := fabricWithSocket(func(fd int) error {
		info := make([]byte, 20)
		fabricOrder.PutUint32(info[0:], fabricGSSetInfo)
		fabricOrder.PutUint64(info[8:], 1<<fabricSSStats)
		if err := fabricEthtoolCall(fd, iface, info); err != nil {
			return err
		}
		if fabricOrder.Uint64(info[8:])&(1<<fabricSSStats) == 0 {
			return fmt.Errorf("no statistics string set")
		}
		n := int(fabricOrder.Uint32(info[16:]))
		if n <= 0 || n > fabricMaxStats {
			return fmt.Errorf("implausible statistics count %d", n)
		}
		strs := make([]byte, 12+n*fabricGStringLen)
		fabricOrder.PutUint32(strs[0:], fabricGStrings)
		fabricOrder.PutUint32(strs[4:], fabricSSStats)
		fabricOrder.PutUint32(strs[8:], uint32(n))
		if err := fabricEthtoolCall(fd, iface, strs); err != nil {
			return err
		}
		vals := make([]byte, 8+n*8)
		fabricOrder.PutUint32(vals[0:], fabricGStats)
		fabricOrder.PutUint32(vals[4:], uint32(n))
		if err := fabricEthtoolCall(fd, iface, vals); err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			name := strs[12+i*fabricGStringLen : 12+(i+1)*fabricGStringLen]
			for j, c := range name {
				if c == 0 {
					name = name[:j]
					break
				}
			}
			out[string(name)] = fabricOrder.Uint64(vals[8+i*8:])
		}
		return nil
	})
	return out, err
}

// Module is ETHTOOL_GMODULEINFO then GMODULEEEPROM. The kernel allows these
// only with CAP_NET_ADMIN, so an unprivileged runner gets EPERM and no optic
// figures — omitted, never zero.
func (fabricIoctl) Module(iface string) ([]byte, error) {
	var eeprom []byte
	err := fabricWithSocket(func(fd int) error {
		info := make([]byte, 44)
		fabricOrder.PutUint32(info[0:], fabricGModuleInfo)
		if err := fabricEthtoolCall(fd, iface, info); err != nil {
			return err
		}
		n := int(fabricOrder.Uint32(info[8:]))
		if n <= 0 {
			return fmt.Errorf("module reports no EEPROM")
		}
		if n > fabricMaxModuleLen {
			n = fabricMaxModuleLen
		}
		buf := make([]byte, 16+n)
		fabricOrder.PutUint32(buf[0:], fabricGModuleEEP)
		fabricOrder.PutUint32(buf[12:], uint32(n))
		if err := fabricEthtoolCall(fd, iface, buf); err != nil {
			return err
		}
		eeprom = buf[16:]
		return nil
	})
	return eeprom, err
}
