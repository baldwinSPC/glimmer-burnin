//go:build !linux

package main

import "fmt"

// devlinkExchange is unavailable off Linux; the runner reports devlink as
// unsupported rather than guessing.
func devlinkExchange(req []byte, dump bool) ([]byte, error) {
	return nil, fmt.Errorf("%w: not Linux", errNetlinkRefused)
}
