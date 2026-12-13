//go:build !unix

package main

import (
	"errors"
	"syscall"
)

func lockDir(string) (func(), error) { return func() {}, nil }

// sessionLive cannot tell here, so a sweep removes nothing.
func sessionLive(string) (bool, error) {
	return false, errors.New("session locks are not supported on this platform")
}

func newSession() *syscall.SysProcAttr { return nil }

func survivesHangup() {}

func processExists(int) (exists, known bool) { return false, false }
