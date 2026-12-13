//go:build !unix

package localrun

// DeviceGroupGaps has no device modes to read off a non-unix host.
func DeviceGroupGaps(RunSpec) []string { return nil }

func amdAccess(int) ([]string, []int64) { return []string{"/dev/kfd", "/dev/dri"}, nil }

// AMDPreflight has no device tree to check on a non-unix host.
func AMDPreflight() error { return nil }
