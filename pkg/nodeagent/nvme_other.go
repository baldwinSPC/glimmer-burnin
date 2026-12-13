//go:build !linux

package nodeagent

import "errors"

// errNVMeUnsupported is readSmartLog off Linux, where the ioctl does not
// exist.
var errNVMeUnsupported = errors.New("the NVMe admin ioctl exists only on Linux")

// readSmartLog off Linux: the NVMe admin ioctl does not exist, so every
// request answers 503 with the reason.
func readSmartLog(devPath string) ([]byte, error) {
	if err := checkCharDevice(devPath); err != nil {
		return nil, err
	}
	return nil, errNVMeUnsupported
}
