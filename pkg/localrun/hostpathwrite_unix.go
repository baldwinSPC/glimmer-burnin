//go:build unix

package localrun

import (
	"fmt"
	"os"
	"syscall"
)

// statScratchDir reads a host directory's owner, group, permission bits and whether
// it carries a POSIX ACL.
func statScratchDir(p string) (dirStat, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return dirStat{}, err
	}
	if !fi.IsDir() {
		return dirStat{}, fmt.Errorf("%s is not a directory", p)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return dirStat{}, fmt.Errorf("%s: no owner to read", p)
	}
	return dirStat{uid: st.Uid, gid: st.Gid, perm: uint32(fi.Mode().Perm()), acl: hasPOSIXACL(p)}, nil
}
