// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// rasWindowBin is ras_window.cc: the shared amd_ras.h window every -rocm runner
// keeps around its run, built into the image beside this wrapper. A variable so
// a test can stand a script in for it.
var rasWindowBin = envOr("BURNIN_HPL_MXP_RAS_WINDOW", "/usr/local/bin/hpl-mxp-ras-window")

const (
	rasReady      = "open"
	rasFailPrefix = "RAS_WINDOW_FAIL: "
	rasKeyPrefix  = "amd_ras_"
	// rasBadPagesKey is the retired-page growth amd_ras.h prints beside the
	// per-block deltas (#953), under host-health's name.
	rasBadPagesKey = "amd_bad_pages_window"
)

// rasWindow is one open amdgpu RAS window: the helper has read every card's
// per-block counters and waits for its stdin to close.
type rasWindow struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Reader
}

// openRASWindow starts the helper and waits until it has read the start
// counters, so the window covers everything launched after it returns.
func openRASWindow() (*rasWindow, error) {
	cmd := exec.Command(rasWindowBin)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out := bufio.NewReader(stdout)
	line, rerr := out.ReadString('\n')
	if strings.TrimSpace(line) != rasReady {
		_ = stdin.Close()
		werr := cmd.Wait()
		return nil, fmt.Errorf("%s did not open its window (read %q, %v; exit %v)", rasWindowBin, line, rerr, werr)
	}
	return &rasWindow{cmd: cmd, stdin: stdin, out: out}, nil
}

// close ends the window. The per-block deltas and the bad-page growth go to stdout as metrics,
// whatever the verdict; failed says a ue or de rose on a card of this pod, and
// why says where. err means the end of the window could not be read.
func (w *rasWindow) close() (failed bool, why string, err error) {
	_ = w.stdin.Close()
	for {
		line, rerr := w.out.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, rasFailPrefix):
			why = strings.TrimPrefix(line, rasFailPrefix)
		case (strings.HasPrefix(line, rasKeyPrefix) || strings.HasPrefix(line, rasBadPagesKey+"=")) &&
			strings.Contains(line, "="):
			k, v, _ := strings.Cut(line, "=")
			metric(k, v)
		case line != "":
			logf("[hpl-mxp] ras window: %s", line)
		}
		if rerr != nil {
			break
		}
	}
	werr := w.cmd.Wait()
	var ee *exec.ExitError
	switch {
	case werr == nil:
		return false, "", nil
	case errors.As(werr, &ee) && ee.ExitCode() == exitFail && why != "":
		return true, why, nil
	default:
		return false, "", fmt.Errorf("%s ended badly: %v", rasWindowBin, werr)
	}
}
