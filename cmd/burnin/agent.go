package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// runAgent is `burnin agent`: the long-lived per-host agent (pkg/nodeagent).
// The same binary runs as a systemd unit on bare metal and as a privileged
// DaemonSet pod in a cluster; docs/node-agent.md has both.
//
// It needs no Kubernetes credentials and reads no secrets. What it holds is
// served on a local unix socket only.
func runAgent(args []string) error {
	if len(args) > 0 && args[0] == "window" {
		return runAgentWindow(args[1:])
	}
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	var cfg nodeagent.Config
	fs.StringVar(&cfg.Socket, "socket", nodeagent.DefaultSocket, "unix socket to serve the snapshot on")
	fs.IntVar(&cfg.SocketGID, "socket-gid", 0, "group to hand the socket to (mode 0660), so unprivileged runners in that group can read it; 0 leaves the group alone")
	fs.StringVar(&cfg.StateDir, "state-dir", nodeagent.DefaultStateDir, "where the last snapshot is persisted, to survive a reboot or lock-up")
	fs.DurationVar(&cfg.Interval, "interval", nodeagent.DefaultInterval, "sampling interval")
	fs.StringVar(&cfg.KmsgPath, "kmsg", nodeagent.DefaultKmsg, "kernel log device")
	fs.StringVar(&cfg.NVMeDevRoot, "nvme-dev-root", nodeagent.DefaultNVMeDevRoot, "where the NVMe controllers' device nodes are, for GET /v1/nvme/smart (in a pod: the host's /dev, mounted)")
	fs.IntVar(&cfg.MaxLevel, "kmsg-level", nodeagent.DefaultMaxLevel, "keep kernel records at this syslog level or more severe (4 = warning)")
	fs.IntVar(&cfg.Keep, "kmsg-keep", nodeagent.DefaultKeep, "how many kernel records to keep")
	fs.StringVar(&cfg.Host.SysfsRoot, "sysfs", "", "sysfs root (default /sys)")
	fs.StringVar(&cfg.Host.ProcRoot, "proc", "", "procfs root (default /proc)")
	fs.DurationVar(&cfg.TelemetryInterval, "node-telemetry-interval", nodetelemetry.DefaultInterval, "node-telemetry sampler period, the series test windows are cut from")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `burnin agent — the per-host node agent

Captures the kernel log, the device inventory, a continuous telemetry sample
and a heartbeat, persists the last sample across a reboot, and serves it as
JSON on a unix socket (GET /v1/snapshot, GET /healthz). For runners that
hold no grant of their own it serves the kernel log (GET /v1/kmsg) and each
NVMe controller's SMART log (GET /v1/nvme/smart). It also runs the
node-telemetry sampler and serves per-test windows of it (POST /v1/windows,
POST /v1/windows/{id}/close, GET /v1/windows/{id}/series). Runs until SIGTERM.

burnin agent window ... is the per-test reader of those windows; see its -h.

`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("agent takes no arguments, got %q", fs.Args())
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	fmt.Fprintf(os.Stderr, "burnin agent %s: serving %s, state in %s\n", version, cfg.Socket, cfg.StateDir)
	return nodeagent.New(cfg).Run(ctx)
}

// runAgentWindow is `burnin agent window`: the reader the operator runs beside
// a test's runner as a native sidecar (#647). It opens a window on the node
// agent when it starts, waits for SIGTERM (which the kubelet sends once the
// runner has exited), closes the window and leaves the node* aggregates as its
// termination message, where the operator reads them.
//
// It never fails the pod. An agent that is absent or unreachable is recorded
// as the reason the window is unavailable, and the operator then merges no
// node* metric at all: a gate on one fails closed, exactly as with no agent.
func runAgentWindow(args []string) error {
	fs := flag.NewFlagSet("agent window", flag.ContinueOnError)
	socket := fs.String("socket", nodeagent.DefaultSocket, "the node agent's unix socket")
	test := fs.String("test", "", "the test this window belongs to")
	attempt := fs.Int("attempt", 0, "the attempt this window belongs to")
	termLog := fs.String("termination-log", "/dev/termination-log", "where the result is left for the operator")
	timeout := fs.Duration("timeout", 10*time.Second, "bound on each request to the agent")
	sinceFlag := fs.String("since", "", "the run's start (RFC 3339): the window then also reports how many unclean stops ended a boot of this node since then")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("agent window takes no arguments, got %q", fs.Args())
	}
	if *attempt < 0 || *attempt > math.MaxInt32 {
		return fmt.Errorf("--attempt %d is out of range", *attempt)
	}
	var since time.Time
	if *sinceFlag != "" {
		var err error
		if since, err = time.Parse(time.RFC3339, *sinceFlag); err != nil {
			return fmt.Errorf("--since: %w", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	c := nodeagent.Client{Socket: *socket, Timeout: *timeout}
	msg := agentWindow(ctx, c, *test, int32(*attempt), since, os.Stdout)
	if err := os.WriteFile(*termLog, msg, 0o600); err != nil {
		// The message is lost, so the operator finds none and treats the
		// window as unavailable. Say why in the log beside it.
		fmt.Fprintf(os.Stderr, "burnin agent window: writing %s: %v\n", *termLog, err)
	}
	return nil
}

// agentWindow opens the window, waits for ctx to end and returns the
// termination message. What the agent answered is also written to log.
func agentWindow(ctx context.Context, c nodeagent.Client, test string, attempt int32, since time.Time, log io.Writer) []byte {
	reqCtx := func() (context.Context, context.CancelFunc) {
		// Not ctx: the close is made AFTER ctx ends, by design.
		return context.WithTimeout(context.Background(), c.Timeout+time.Second)
	}
	octx, cancel := reqCtx()
	w, err := c.OpenWindow(octx, test, attempt, since)
	cancel()
	if err != nil {
		reason := "opening a window on the node agent at " + c.Socket + ": " + err.Error()
		fmt.Fprintf(log, "burnin agent window: %s\n", reason)
		<-ctx.Done()
		return nodeagent.EncodeTermination(nodeagent.Termination{Unavailable: reason})
	}
	fmt.Fprintf(log, "burnin agent window: opened %s for %s attempt %d at %s\n", w.ID, test, attempt, w.Opened.Format(time.RFC3339Nano))
	<-ctx.Done()
	cctx, cancel := reqCtx()
	res, err := c.CloseWindow(cctx, w.ID)
	cancel()
	if err != nil {
		reason := "closing window " + w.ID + " on the node agent: " + err.Error()
		fmt.Fprintf(log, "burnin agent window: %s\n", reason)
		return nodeagent.EncodeTermination(nodeagent.Termination{Opened: w.Opened, Unavailable: reason})
	}
	if b, err := json.Marshal(res); err == nil {
		fmt.Fprintf(log, "%s\n", b)
	}
	return nodeagent.EncodeTermination(nodeagent.Termination{
		Opened: res.Opened, Closed: res.Closed, Samples: res.Samples, Metrics: res.Metrics,
	})
}
