package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

// The reboot action: an ORDERLY reboot of the host, asked of its init.
//
// The pod runs privileged in the host PID namespace, so PID 1 here is the
// host's init. systemd documents SIGRTMIN+5 to PID 1 as "reboots the machine,
// starts the reboot.target unit" — the same transaction `systemctl reboot`
// starts — so services stop, filesystems sync and unmount, and the kubelet
// goes down the way it would for any planned reboot. SIGRTMIN is 34 under the
// glibc systemd is built with, making the signal 39.
//
// Deliberately NOT reboot(2), and not /proc/sysrq-trigger: both reset the
// machine without stopping anything, which is a power cut by another name and
// would make a filesystem fault look like a hardware one. A host whose PID 1 is
// not systemd is refused (exit 3) rather than rebooted some other way.

const systemdRebootSignal = syscall.Signal(34 + 5) // SIGRTMIN+5

type rebooter interface {
	initName() (string, error)
	signalInit(sig syscall.Signal) error
	wait()
}

type hostRebooter struct{}

func (hostRebooter) initName() (string, error) {
	b, err := os.ReadFile("/proc/1/comm")
	return strings.TrimSpace(string(b)), err
}

func (hostRebooter) signalInit(sig syscall.Signal) error { return syscall.Kill(1, sig) }

// wait outlives the reboot: the pod is meant to end with the machine.
func (hostRebooter) wait() { time.Sleep(24 * time.Hour) }

func runReboot(r rebooter, w io.Writer) int {
	name, err := r.initName()
	if err != nil {
		return errorOut(w, "could not read the host's PID 1 (%v); is the pod in the host PID namespace?", err)
	}
	if name != "systemd" {
		return errorOut(w, "the host's PID 1 is %q, not systemd; an orderly reboot is only asked of systemd, and nothing was rebooted", name)
	}
	if err := r.signalInit(systemdRebootSignal); err != nil {
		return errorOut(w, "signalling the host's systemd to reboot failed: %v; nothing was rebooted", err)
	}
	// Flushed now: once the reboot starts nothing after this line is certain
	// to reach the log.
	fmt.Fprintln(w, "asked the host's systemd for an orderly reboot")
	r.wait()
	// Still here a day later: systemd accepted the signal and did not reboot.
	return errorOut(w, "systemd accepted the reboot signal but the host did not reboot")
}
