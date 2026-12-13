//go:build !unix

package localrun

import "errors"

// statScratchDir has no owner or mode bits to read off a non-unix host.
func statScratchDir(string) (dirStat, error) {
	return dirStat{}, errors.New("no unix owner or mode on this host")
}
