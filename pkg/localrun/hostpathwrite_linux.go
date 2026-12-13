//go:build linux

package localrun

import "syscall"

// hasPOSIXACL reports whether a path carries an access ACL. An ACL can grant
// the runner's uid what the mode bits withhold, so the check stands aside.
func hasPOSIXACL(p string) bool {
	n, err := syscall.Getxattr(p, "system.posix_acl_access", nil)
	return err == nil && n > 0
}
