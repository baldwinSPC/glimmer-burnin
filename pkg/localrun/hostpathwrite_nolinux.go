//go:build unix && !linux

package localrun

// hasPOSIXACL: a container runtime's bind mounts are Linux's; elsewhere only
// the mode bits are read.
func hasPOSIXACL(string) bool { return false }
