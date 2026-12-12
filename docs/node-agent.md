# The node agent

`burnin agent` is an optional, long-lived process, one per host. It owns the
things no single runner can:

- **Kernel-log capture.** It follows `/dev/kmsg` and keeps the most recent
  records at warning or worse (`--kmsg-level`, `--kmsg-keep`), with overruns
  counted rather than hidden. Reading the kernel log needs uid 0 and a device
  grant. With the agent holding that grant, runners can stay unprivileged.
- **Device inventory.** It probes once at start, through the same
  `pkg/hostinfo` probe `burnin run` uses on a bare host.
- **Continuous telemetry.** Every `--interval` (10 s by default) it reads
  temperature and power for each accelerator. AMD values come from amdgpu's
  hwmon files in sysfs. NVIDIA values come from **one** `nvidia-smi` call for
  the whole host, never one per GPU. It keeps sampling between test kinds.
- **A heartbeat that survives the host.** Each sample is written to
  `--state-dir` with an fsync and an atomic rename. On SIGTERM the agent writes
  one more sample marked `cleanStop`. When the agent starts under a new boot id,
  it reports the previous boot's last heartbeat, its last kernel records and
  whether it stopped cleanly. A node that hard-locked mid-test therefore leaves
  evidence that the next boot can read.

It serves all of this as JSON on a unix socket:

```sh
curl --unix-socket /run/glimmer-burnin/agent.sock http://agent/v1/snapshot
curl --unix-socket /run/glimmer-burnin/agent.sock http://agent/healthz   # 503 once 3 intervals pass without a sample
```

The format is `pkg/nodeagent.Snapshot`, schema
`glimmer-burnin.nodeagent/v1`. The rule is the same as everywhere else in this
project: **absent, never guessed.** A reading the agent could not take is
omitted, not zero. A source it could not open is named in `unavailable` with
the reason. An empty kernel-record list next to `kernelLog.unavailable` says
nothing about the host.

**The agent produces evidence, not verdicts.** Nothing it serves passes or
fails a node. The operator and `burnin run` do not use it yet (see "Not yet"
below). Installing it changes no run's outcome.

## On bare metal: systemd

```sh
install -m 0755 burnin /usr/local/bin/burnin        # the signed release binary
install -m 0644 config/agent/glimmer-burnin-agent.service /etc/systemd/system/
systemctl daemon-reload && systemctl enable --now glimmer-burnin-agent
```

The unit runs as root with only `CAP_SYSLOG` in its bounding set. It mounts
the filesystem read-only except for its runtime directory (`/run/glimmer-burnin`)
and state directory (`/var/lib/glimmer-burnin`).

## In a cluster: DaemonSet

```sh
kubectl apply -f config/agent/daemonset.yaml
```

The DaemonSet runs `/burnin agent` from the operator's own image, so there is
no second image to publish and pin. Its tag moves with
`config/manager/manager.yaml`. **Operator images published before the agent
existed do not contain `/burnin`.** Use an image built from the commit that
added the agent, or a later one.

It is granted:

| Grant | Why |
|---|---|
| `privileged: true`, `runAsUser: 0`, `/dev/kmsg` as a `CharDevice` hostPath | Reading the kernel log needs all three on these nodes. Any one alone reads EPERM or finds no device (`runners/host-health/README.md`). |
| `/run/glimmer-burnin` hostPath | The socket, so runners and host tools can reach it. |
| `/var/lib/glimmer-burnin` hostPath | The persisted sample that outlives a reboot. |
| `tolerations: [{operator: Exists}]` | It must stay on tainted accelerator nodes and on cordoned nodes under burn-in. |

It is not granted:

| Not granted | Why not |
|---|---|
| A service account token (`automountServiceAccountToken: false`) | The agent never talks to the apiserver. It holds no Kubernetes credentials and reads no secrets. |
| `hostPID`, `hostNetwork`, `hostIPC` | It reads only files that are not namespaced: the kernel log, PCI sysfs and `/proc/stat`. It serves on a socket in a hostPath. |

`hack/chart` asserts the image tag and these grants.

The operator image is distroless. A host's `nvidia-smi` is a glibc binary and
does not run there, so in the DaemonSet NVIDIA telemetry reports
`nvidia-smi: not on PATH`. AMD telemetry, the kernel log, inventory and
heartbeat are unaffected. The systemd unit sees the host's `nvidia-smi`.
In-process NVML (below) removes this gap.

## Reading the socket from a runner

The socket is mode `0660`. The kernel log can carry addresses that a host
restricts with `dmesg_restrict`, so the socket is not world-readable. To let an
unprivileged runner read it:

1. Start the agent with `--socket-gid=<gid>`.
2. Give the runner that gid as a supplemental group.
3. Mount `/run/glimmer-burnin` into the runner.

## Not yet

This is the first part of #647. Each item below is a follow-up:

- **Runners and the operator consuming the socket.** For example, host-health
  could read kernel records from the agent instead of needing its own
  privileged grant, and the operator could treat a stale heartbeat or a
  previous boot without a clean stop as evidence on the run. Today nothing
  reads the socket except a person or a tool.
- **In-process NVML** for host-health counters on large nodes, moved here from
  #624. It needs `dlopen`, which Go only gets through cgo. That is a build and
  image decision tied to the implementation-language record (#698), so it is
  not taken here.
- **The implementation language.** The agent is written in Go because the rest
  of the project is, and the sampler spike showed Go is viable. If #698 decides
  otherwise, the socket API and the `Snapshot` schema are the contract a
  rewrite keeps.
