//go:build linux

package nodeagent

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// nvmeAdminCmd is struct nvme_passthru_cmd from <linux/nvme_ioctl.h>. It is
// the same layout runners/host-health/nvme_linux.go issues; that runner's
// sources are standard-library only and live in package main, so the two
// cannot share a file. nvme_linux_test.go holds the constants to theirs.
type nvmeAdminCmd struct {
	opcode      uint8
	flags       uint8
	rsvd1       uint16
	nsid        uint32
	cdw2        uint32
	cdw3        uint32
	metadata    uint64
	addr        uint64
	metadataLen uint32
	dataLen     uint32
	cdw10       uint32
	cdw11       uint32
	cdw12       uint32
	cdw13       uint32
	cdw14       uint32
	cdw15       uint32
	timeoutMs   uint32
	result      uint32
}

// NVME_IOCTL_ADMIN_CMD is _IOWR('N', 0x41, struct nvme_passthru_cmd), in the
// layout amd64 and arm64 use.
const (
	nvmeIoctlAdminCmd = 3<<30 | 72<<16 | 'N'<<8 | 0x41
	nvmeAdminGetLog   = 0x02
	nvmeLogSmart      = 0x02
	nvmeNsidAll       = 0xffffffff
)

// readSmartLog fetches the SMART / Health log page from a controller's
// character device with the admin passthrough ioctl. It needs CAP_SYS_ADMIN.
func readSmartLog(devPath string) ([]byte, error) {
	if err := checkCharDevice(devPath); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(devPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // an ioctl handle; nothing was written

	buf := make([]byte, NVMeSmartLogLen)
	cmd := nvmeAdminCmd{
		opcode: nvmeAdminGetLog,
		nsid:   nvmeNsidAll,
		// G103: the NVMe admin ioctl ABI takes the buffer's address.
		addr:    uint64(uintptr(unsafe.Pointer(&buf[0]))), //nolint:gosec // G103: ioctl ABI, see above
		dataLen: NVMeSmartLogLen,
		cdw10:   nvmeLogSmart | (NVMeSmartLogLen/4-1)<<16,
	}
	status, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), nvmeIoctlAdminCmd, uintptr(unsafe.Pointer(&cmd))) //nolint:gosec // G103: ioctl ABI
	runtime.KeepAlive(buf)
	runtime.KeepAlive(&cmd)
	switch errno {
	case 0:
	case syscall.EPERM, syscall.EACCES:
		return nil, fmt.Errorf("the SMART log needs CAP_SYS_ADMIN on %s: %w", devPath, errno)
	default:
		return nil, fmt.Errorf("SMART log ioctl on %s: %w", devPath, errno)
	}
	if status != 0 {
		return nil, fmt.Errorf("the controller rejected the SMART log request on %s with NVMe status %#x", devPath, status)
	}
	return buf, nil
}
