package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
)

// runAgent is `burnin agent`: the long-lived per-host agent (pkg/nodeagent).
// The same binary runs as a systemd unit on bare metal and as a privileged
// DaemonSet pod in a cluster; docs/node-agent.md has both.
//
// It needs no Kubernetes credentials and reads no secrets. What it holds is
// served on a local unix socket only.
func runAgent(args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	var cfg nodeagent.Config
	fs.StringVar(&cfg.Socket, "socket", nodeagent.DefaultSocket, "unix socket to serve the snapshot on")
	fs.IntVar(&cfg.SocketGID, "socket-gid", 0, "group to hand the socket to (mode 0660), so unprivileged runners in that group can read it; 0 leaves the group alone")
	fs.StringVar(&cfg.StateDir, "state-dir", nodeagent.DefaultStateDir, "where the last snapshot is persisted, to survive a reboot or lock-up")
	fs.DurationVar(&cfg.Interval, "interval", nodeagent.DefaultInterval, "sampling interval")
	fs.StringVar(&cfg.KmsgPath, "kmsg", nodeagent.DefaultKmsg, "kernel log device")
	fs.IntVar(&cfg.MaxLevel, "kmsg-level", nodeagent.DefaultMaxLevel, "keep kernel records at this syslog level or more severe (4 = warning)")
	fs.IntVar(&cfg.Keep, "kmsg-keep", nodeagent.DefaultKeep, "how many kernel records to keep")
	fs.StringVar(&cfg.Host.SysfsRoot, "sysfs", "", "sysfs root (default /sys)")
	fs.StringVar(&cfg.Host.ProcRoot, "proc", "", "procfs root (default /proc)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `burnin agent — the per-host node agent

Captures the kernel log, the device inventory, a continuous telemetry sample
and a heartbeat, persists the last sample across a reboot, and serves it as
JSON on a unix socket (GET /v1/snapshot, GET /healthz). Runs until SIGTERM.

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
