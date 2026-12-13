// Command node-cycle is the entrypoint of the runner image for the
// "node-cycle" TestKind (#764). It performs ONE disruptive action per pod; the
// operator drives the loop around it, because a loop that reboots the machine
// it runs on cannot be driven from that machine.
//
// BURNIN_CYCLE_ACTION selects the action:
//
//	power-cycle  POST Redfish ComputerSystem.Reset to the node's BMC, from an
//	             off-node pod (reset.go). Exit 0 once the BMC accepted it.
//	reboot       ask the host's systemd for an orderly reboot (reboot.go), from
//	             a privileged pod in the host PID namespace. It does not exit:
//	             the reboot ends it.
//	link-flap    flap one named interface BURNIN_CYCLE_COUNT times and report
//	             retrain time and error deltas (linkflap.go), from a pod on the
//	             host network with CAP_NET_ADMIN. The node is not rebooted, so
//	             this one does run its own loop.
//
// Exit codes are the project's: 0 done, 1 a hardware verdict (only link-flap
// renders one: a link that did not retrain), 3 the action could not be taken.
// A refusal — an interface that carries the node's default route, a BMC that
// does not advertise the requested ResetType, a host whose PID 1 is not
// systemd — is always 3: it judges nothing about the hardware.
//
// Dependencies: the standard library only (the image build is a throwaway
// module with GOPROXY=off).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitError = 3
)

func main() {
	action := os.Getenv("BURNIN_CYCLE_ACTION")
	ctx := context.Background()
	// SIGTERM (the kubelet stopping the pod) cancels the action instead of
	// killing the process, so a flap that was holding the link down sets it
	// up again on the way out, and a Reset still in flight is abandoned with
	// an Error. Without this the defers never ran: a SIGTERM mid-flap left
	// the interface down. reboot is excluded: it is meant to end with the
	// machine, and a SIGTERM there is the reboot arriving.
	stop := func() {}
	if strings.TrimSpace(action) != "reboot" {
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	}
	code := run(ctx, action, os.Stdout)
	stop()
	os.Exit(code)
}

// kv writes one key=value line, sanitized, to w.
func kv(w io.Writer, key, value string) {
	fmt.Fprintf(w, "%s=%s\n", key, sanitize(value))
}

func errorOut(w io.Writer, format string, args ...any) int {
	fmt.Fprintf(w, "NODE_CYCLE_ERROR: %s\n", sanitize(fmt.Sprintf(format, args...)))
	return exitError
}

func run(ctx context.Context, action string, w io.Writer) (code int) {
	defer func() {
		if p := recover(); p != nil {
			logf("panic: %v\n%s", p, debug.Stack())
			code = errorOut(w, "runner panicked: %v", p)
		}
	}()
	switch strings.TrimSpace(action) {
	case "power-cycle":
		return runPowerCycle(ctx, resetConfigFromEnv(), w)
	case "reboot":
		return runReboot(hostRebooter{}, w)
	case "link-flap":
		return runLinkFlap(ctx, linkFlapConfigFromEnv(), hostLinks{}, w)
	default:
		return errorOut(w, "BURNIN_CYCLE_ACTION=%q is not power-cycle, reboot or link-flap; the operator sets it from spec.cycle", action)
	}
}
