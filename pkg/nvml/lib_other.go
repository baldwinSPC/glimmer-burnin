// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build !cgo || !(linux || darwin)

package nvml

import "fmt"

// A binary built without cgo cannot dlopen, so it has no NVML. The runner
// images and the released CLI are built this way; they keep reading NVIDIA
// devices through nvidia-smi.
func systemLib() Lib { return noLib{} }

type noLib struct{}

func (noLib) Open() error {
	return fmt.Errorf("%w: this binary was built without cgo, so it cannot load libnvidia-ml", ErrUnavailable)
}
func (noLib) DeviceByPCIBusID(string) (Device, Return)       { return 0, ErrUninitialized }
func (noLib) Temperature(Device) (uint32, Return)            { return 0, ErrUninitialized }
func (noLib) HotspotTemperature(Device) (uint32, Return)     { return 0, ErrUninitialized }
func (noLib) PowerUsage(Device) (uint32, Return)             { return 0, ErrUninitialized }
func (noLib) EccModeCurrent(Device) (uint32, Return)         { return 0, ErrUninitialized }
func (noLib) VolatileEccTotal(Device, bool) (uint64, Return) { return 0, ErrUninitialized }
func (noLib) RemappedRows(Device) (bool, bool, Return)       { return false, false, ErrUninitialized }
func (noLib) PCIeLink(Device, PCIeQuery) (uint32, Return)    { return 0, ErrUninitialized }
func (noLib) ErrorString(rc Return) string                   { return errorString(rc) }
