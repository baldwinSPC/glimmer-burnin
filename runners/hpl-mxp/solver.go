// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The wrapper is CGO-free and standard-library-only, so everything it needs to
// know about the accelerators comes from the solver binary, which carries the
// CUDA runtime, device_fold.h and the dlopen()ed NVML: `probe` before the
// first solve, `watch` for the whole window.

// probeResult is what `hpl-mxp-solver probe` established.
type probeResult struct {
	devices     int
	minMemBytes uint64
	identities  []string
	// problem is why no solve may start, or "". Every reason is an Error:
	// a budget the runtime does not match, no device, an image with no code
	// for a part in the box, a probe that could not run.
	problem string
	// failure is the node's own fault, found before any solve: it is known
	// to carry accelerators (BURNIN_EXPECTED_ACCELERATORS) that this pod
	// cannot see. A Fail, and it outranks every problem above.
	failure string
}

var probeDevice = regexp.MustCompile(`^probe_device=(\d+) cc=(\S+) mem=(\d+) bus=(\S+) name=(.*)$`)

// parseProbe reads the probe's stdout and exit status.
func parseProbe(out string, exit int) probeResult {
	var p probeResult
	var errs, nokernel []string
	visible := -1
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if m := probeDevice.FindStringSubmatch(line); m != nil {
			p.devices++
			p.identities = append(p.identities, fmt.Sprintf("%s (CC %s, %s)", strings.TrimSpace(m[5]), m[2], m[4]))
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "probe_visible":
			if v, err := strconv.Atoi(value); err == nil {
				visible = v
			}
		case "probe_min_mem_bytes":
			if v, err := strconv.ParseUint(value, 10, 64); err == nil {
				p.minMemBytes = v
			}
		case "probe_fail":
			p.failure = value
		case "probe_error":
			errs = append(errs, value)
		case "probe_nokernel":
			nokernel = append(nokernel, value)
		}
	}
	switch {
	case p.failure != "":
	case len(errs) > 0:
		p.problem = strings.Join(errs, "; ")
	case len(nokernel) > 0:
		p.problem = fmt.Sprintf("this image carries no code the device can load for compute capability %s (built for %s); rebuild with CUDA_GENCODE covering it",
			strings.Join(nokernel, ", "), builtGencode)
	case exit != 0:
		p.problem = fmt.Sprintf("the device probe exited %d without saying why", exit)
	case visible < 1 || p.devices == 0:
		p.problem = "the device probe found no NVIDIA accelerator; nothing to solve on (is the nvidia.com/gpu device plugin allocating to this pod?)"
	case p.devices != visible:
		p.problem = fmt.Sprintf("the device probe reported %d of %d visible device(s)", p.devices, visible)
	}
	return p
}

// probe runs the solver's probe mode.
func probe(path string) probeResult {
	var out bytes.Buffer
	cmd := exec.Command(path, "probe")
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	exit := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			return probeResult{problem: fmt.Sprintf("cannot run the device probe %s: %v", path, err)}
		}
		exit = ee.ExitCode()
	}
	p := parseProbe(out.String(), exit)
	for i, id := range p.identities {
		logf("[hpl-mxp] device %d: %s", i, id)
	}
	return p
}

// ── power and temperature over the window ───────────────────────────────────

// watcher is `hpl-mxp-solver watch` running for the window. It samples NVML
// for every device this pod was allocated until its stdin is closed, then
// prints the node's worst device, already folded, as key=value lines.
type watcher struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   bytes.Buffer
	err   error
}

func startWatcher(path string, windowS int, period time.Duration) *watcher {
	w := &watcher{}
	w.cmd = exec.Command(path, "watch",
		"--period-ms", strconv.FormatInt(period.Milliseconds(), 10),
		"--window-s", strconv.Itoa(windowS))
	w.cmd.Stdout = &w.out
	w.cmd.Stderr = os.Stderr
	if w.stdin, w.err = w.cmd.StdinPipe(); w.err != nil {
		return w
	}
	w.err = w.cmd.Start()
	return w
}

// finish ends the window and forwards the watcher's metrics.
//
// Each is the WORST device on the node, folded by device_fold.h in the
// registry's direction (Max for all three), and each is OMITTED where no
// device produced a reading — a node whose NVML is unreadable reports nothing
// rather than a zero, so a gate on it fails that node instead of certifying
// it. Across the ranks of a group the same names combine Max, and the stored
// readings name the rank that gave each value: the per-tray dissent a
// rack-level run is for.
func (w *watcher) finish() {
	if w.err != nil {
		logf("[hpl-mxp] the power/temperature watcher did not start (%v); the thermal metrics are omitted, not zero", w.err)
		return
	}
	_ = w.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- w.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			logf("[hpl-mxp] the power/temperature watcher exited: %v", err)
		}
	case <-time.After(30 * time.Second):
		_ = w.cmd.Process.Kill()
		<-done
		logf("[hpl-mxp] the power/temperature watcher did not stop; its readings are discarded")
		return
	}
	forwardMetrics(w.out.String())
}

// metricKey is the shape of a key the watcher may forward: the runner's raw
// snake_case vocabulary, nothing else.
var metricKey = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// forwardMetrics re-emits the watcher's key=value lines, and only those.
func forwardMetrics(out string) {
	for _, raw := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if !ok || !metricKey.MatchString(key) || value == "" {
			continue
		}
		metric(key, value)
	}
}
