//go:build !unix

package main

import "syscall"

func lockDir(string) (func(), error) { return func() {}, nil }

func newSession() *syscall.SysProcAttr { return nil }

func survivesHangup() {}
