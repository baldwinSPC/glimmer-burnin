# The node agent

`burnin agent` is an optional, long-lived process, one per host. It owns the
things no single runner can:

- **Kernel-log capture.** It follows `/dev/kmsg` and keeps the most recent
  records at warning or worse (`--kmsg-level`, `--kmsg-keep`), with overruns
  counted rather than hidden. Reading the kernel log needs uid 0 and a device
  grant. With the agent holding that grant, runners can stay unprivileged:
  host-health reads its kernel records through the agent
  ([below](#kernel-records-for-host-health)).
- **The NVMe SMART log.** Each controller's SMART / Health log is an admin
  ioctl on `/dev/nvmeN`, which needs `CAP_SYS_ADMIN`. The agent holds it, so
  host-health reads the log through the agent
  ([below](#the-nvme-smart-log-for-host-health)) and stays unprivileged.
- **Device inventory.** It probes once at start, through the same
  `pkg/hostinfo` probe `burnin run` uses on a bare host.
- **Continuous telemetry.** Every `--interval` (10 s by default) it reads
  temperature and power for each accelerator. AMD values come from amdgpu's
  hwmon files in sysfs. NVIDIA values come from NVML, read in process
  (`pkg/nvml`, [below](#in-process-nvml)). Where NVML is not available they
  come from **one** `nvidia-smi` call for the whole host, never one per GPU.
  It keeps sampling between test kinds.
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
fails a node. The one thing the operator reads from it is each test's
node-telemetry window, and only when a profile asks for it with
`spec.nodeAgent` (below). Installing the agent alone changes no run's outcome.

## On bare metal: systemd

```sh
install -m 0755 burnin /usr/local/bin/burnin        # the signed release binary
install -m 0644 config/agent/glimmer-burnin-agent.service /etc/systemd/system/
systemctl daemon-reload && systemctl enable --now glimmer-burnin-agent
```

The unit runs as root with only `CAP_SYSLOG` (the kernel log) and
`CAP_SYS_ADMIN` (the NVMe SMART log) in its bounding set. It mounts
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
| The host's `/dev`, read-only at `/host/dev`, and `--nvme-dev-root=/host/dev` | The NVMe SMART log: an admin ioctl on `/dev/nvmeN`, with `CAP_SYS_ADMIN` from `privileged`. A privileged pod is not reliably given the host's device nodes on these nodes, so they are mounted. |
| `tolerations: [{operator: Exists}]` | It must stay on tainted accelerator nodes and on cordoned nodes under burn-in. |
| `NVIDIA_VISIBLE_DEVICES=all`, `NVIDIA_DRIVER_CAPABILITIES=utility` (chart: `nodeAgent.nvidiaDriverInjection`, on by default) | Asks the NVIDIA Container Toolkit to inject the driver's `libnvidia-ml` (and `nvidia-smi`), which the agent `dlopen`s for [in-process NVML](#in-process-nvml). `utility` is the NVML-only capability: no compute, no CUDA. It is the same environment request every NVIDIA runner image makes. On a node without the toolkit it does nothing. |

It is not granted:

| Not granted | Why not |
|---|---|
| A service account token (`automountServiceAccountToken: false`) | The agent never talks to the apiserver. It holds no Kubernetes credentials and reads no secrets. |
| `hostPID`, `hostNetwork`, `hostIPC` | It reads only files that are not namespaced: the kernel log, PCI sysfs and `/proc/stat`. It serves on a socket in a hostPath. |
| An `nvidia.com/gpu` request | The agent reads NVML and holds no GPU. A device-plugin request would take a GPU away from the tests on every node. The environment above gets the driver's libraries without one. |

`hack/chart` asserts the image tag and these grants.

### In-process NVML

The agent reads NVIDIA devices through NVML in its own process. It `dlopen`s
the driver's `libnvidia-ml.so.1` at run time and never links it, as the CUDA
runners do (`runners/common/nvml_dynamic.h`). It reads temperature and power
for the snapshot, and the ECC, row-remap and PCIe-link fields of the
`nvidiamem` node-telemetry source.

Go reaches `dlopen` only through cgo. So the operator image builds `/burnin`
with cgo, on the glibc distroless base `gcr.io/distroless/cc-debian13`, pinned
by digest. The maintainer decided this on 20 Dec 2026. The manager in the same
image stays a static, CGO-free binary.

The binary does not need NVML to start. Without `libnvidia-ml` on the loader
path, NVML reports "not available", and the agent falls back to one
`nvidia-smi` call. If that fails too, the snapshot lists both reasons under
`unavailable`, and every NVIDIA value is absent, never zero. The released CLI
and the runner images are built without cgo, so they always use `nvidia-smi`.

Only NVML's `NOT_SUPPORTED` makes a reading n/a. A lost GPU, an unknown error
or an entry point the library lacks makes it unreadable. These are the same
rules the `nvidia-smi` path and the CUDA runners use.

In the DaemonSet, the pod's environment asks the NVIDIA Container Toolkit for
the driver's libraries (`NVIDIA_VISIBLE_DEVICES=all`,
`NVIDIA_DRIVER_CAPABILITIES=utility`; the grant is in the table above). The
toolkit injects from that environment, as it does for the NVIDIA runner
images ([docs/vendors/nvidia.md](vendors/nvidia.md)). A node whose toolkit does
not inject from it, or a chart install with
`nodeAgent.nvidiaDriverInjection=false`, reports NVML not available, and
NVIDIA telemetry falls back to `nvidia-smi`. AMD telemetry, the kernel log,
inventory and heartbeat are unaffected. A systemd install built with cgo loads
the host's `libnvidia-ml` directly.

## Reading the socket from a runner

The socket is mode `0660`. The kernel log can carry addresses that a host
restricts with `dmesg_restrict`, so the socket is not world-readable. To let an
unprivileged runner read it:

1. Start the agent with `--socket-gid=<gid>`.
2. Give the runner that gid as a supplemental group.
3. Mount `/run/glimmer-burnin` into the runner.

For host-health the operator does this when the profile sets `spec.nodeAgent`
(below), so the test declares no `hostPaths` or `supplementalGroups` of its
own. Its runner, and a fault watcher's, gets:

- `socketDir`, read-only, at the same path;
- `socketGroup` as a supplemental group;
- `BURNIN_NODE_AGENT_SOCKET=<socketDir>/agent.sock`, the variable host-health
  reads the socket's path from;
- the socket itself as a `hostPath` of type `Socket`, mounted at an unused
  path. The kubelet does not start the pod until the agent's socket exists on
  the node, so on a node where the agent is not running the pod waits in
  `ContainerCreating`. Once the test's window has passed, the attempt is an
  Error, as for any pod that never starts. It never runs without the agent's
  socket and reads the kernel log some other way.

A test that already mounts `socketDir` keeps its own mount, and a
`BURNIN_NODE_AGENT_SOCKET` in its `spec.runner.env` wins. Other kinds are not
given the socket.

## Kernel records for host-health

`host-health` reads the kernel log for Xid, MCE, EDAC, AER, amdgpu and GHES
records. Reading `/dev/kmsg` itself needs `privileged: true` and
`runAsUser: 0`. When the agent's socket is mounted into it, it asks the agent
instead and needs neither. The operator mounts it when the profile sets
`spec.nodeAgent` (above); a test can also mount it itself:

```yaml
spec:
  kind: host-health
  runner:
    hostPaths:
      - path: /run/glimmer-burnin
        mountPath: /run/glimmer-burnin
        type: Directory
    supplementalGroups: [2001] # the agent's --socket-gid
```

```sh
curl --unix-socket /run/glimmer-burnin/agent.sock http://agent/v1/kmsg            # every record the ring holds
curl --unix-socket /run/glimmer-burnin/agent.sock 'http://agent/v1/kmsg?after=N'  # only records after sequence number N
```

Each request opens `/dev/kmsg` afresh and drains it to the end. It returns every
record at every level, verbatim, in `pkg/nodeagent.KmsgResult` (schema
`glimmer-burnin.nodeagent.kmsg/v1`). `oldest` and `newest` are the ring's
bounds. A reader that asked for records after `N` and gets `oldest` above
`N+1` knows records were overwritten before it asked. `overrun` says the
kernel overwrote records during the drain. A log that cannot be opened, or a
record that does not parse, answers `503` with the reason. The follower behind
`/v1/snapshot` is not used here: it keeps only warning and worse, and only the
last `--kmsg-keep`.

host-health makes the same two reads it makes of `/dev/kmsg`, so its counters
mean the same on either path, and it reports `xidSource=agent`. With the
socket mounted, the agent is its only kernel-log source. An agent that cannot
be reached, or whose answer has an error, another schema, an overrun or a gap,
leaves the node unjudged (Error). It is never quietly replaced by a narrower
source. The details are in
[`runners/host-health/README.md`](../runners/host-health/README.md#the-kernel-log-through-the-node-agent).

## The NVMe SMART log for host-health

host-health reads each NVMe controller's SMART / Health log (log page `02h`)
at both ends of its window. The log is an NVMe admin command, an ioctl on
`/dev/nvmeN` that needs `CAP_SYS_ADMIN`. With the agent's socket mounted, the
runner asks the agent instead:

```sh
curl --unix-socket /run/glimmer-burnin/agent.sock 'http://agent/v1/nvme/smart?controller=nvme0'
```

The answer is `pkg/nodeagent.NVMeSmartResult` (schema
`glimmer-burnin.nodeagent.nvme-smart/v1`): the controller's name and the raw
512-byte page, base64 in JSON. The agent decodes nothing. host-health decodes
the page with the decoder it uses on the direct path, so every NVMe key means
the same on either path. A name that is not `nvmeN` answers `400`. A device
that is missing or not a character device, an ioctl the kernel or the
controller refuses, or a page that is not 512 bytes answers `503` with the
reason. `--nvme-dev-root` (default `/dev`) says where the device nodes are; the
shipped DaemonSet mounts the host's `/dev` at `/host/dev` and passes that.

**Fail closed.** With the socket mounted, the agent is host-health's only
SMART source. An agent that cannot be reached or that answers anything but a
whole page, including one from before this endpoint existed (`404`), leaves
that controller unread. The node-wide NVMe keys are then omitted, never zero,
and the run is an **Error**. host-health does not try its own ioctl. Details
are in
[`runners/host-health/README.md`](../runners/host-health/README.md#the-nvme-smart-log-through-the-node-agent).

## Test windows: node* metrics in a cluster

The agent runs the same `pkg/nodetelemetry` sampler that `burnin run` runs,
every `--node-telemetry-interval` (default `1s`), for as long as it is up. A
consumer cuts that series into test windows:

```sh
curl --unix-socket /run/glimmer-burnin/agent.sock -X POST 'http://agent/v1/windows?test=soak&attempt=1'
curl --unix-socket /run/glimmer-burnin/agent.sock http://agent/v1/windows/<id>/series   # node-telemetry.jsonl so far
curl --unix-socket /run/glimmer-burnin/agent.sock -X POST http://agent/v1/windows/<id>/close
```

Closing returns the window's `node*` aggregates, the same numbers `burnin run`
merges into an attempt's metrics, in `pkg/nodeagent.WindowResult` (schema
`glimmer-burnin.nodeagent.window/v1`). A metric the node could not measure is
`n/a` with its reason. Windows live in memory only. At most 32 are open at once;
opening another evicts the oldest, whose close then answers `410 Gone`. Each
window keeps at most 1 MiB of series, and `seriesTruncated` says when it was
cut. The aggregates do not depend on the series.

A profile turns this on for the operator:

```yaml
spec:
  nodeAgent:
    image: ghcr.io/baldwinspc/glimmer-burnin:v0.12.2  # the operator's image: it carries /burnin
    # socketGroup: 2001                                # the agent's --socket-gid; the default
    # socketDir: /run/glimmer-burnin                   # the default
```

Every runner pod of the run then gets a native sidecar (an initContainer with
`restartPolicy: Always`, Kubernetes 1.29 or later) running `burnin agent
window`. It opens a window as the pod starts. The kubelet stops it only after
the runner has exited, and it then closes the window and leaves the aggregates
as its termination message. The pod is terminal only once the sidecar has
stopped, so the operator finds the message in the pod status it already reads.
It needs no log read, no socket of its own and no new RBAC. The operator
merges the metrics the way `burnin run` does. It never overwrites a name the
runner reported, it merges `n/a` as unmeasurable, and it merges nothing into a
runner that reported nothing.

**Absent, never zero.** If the operator cannot show that the window covered
the whole runner, it merges **no** `node*` metric, and a gate on one fails
closed exactly as it does with no agent installed. That covers an agent that
is absent or unreachable, a missing or unreadable message, a sidecar that
restarted, and a window that opened after the runner started. The reason goes
into the test's result message and the operator's log, and the sidecar's own log (`kubectl logs <pod> -c
node-telemetry`) holds the full answer with every `n/a` reason.

The sidecar is granted only what reading the socket needs:

| Grant | Why |
|---|---|
| `socketDir` as a read-only `hostPath` (type `DirectoryOrCreate`) | Where the socket is. On a node with no agent the kubelet creates the empty directory, as the agent's DaemonSet would. The runner still runs, and only the window is reported unavailable. |
| `runAsUser: 65532`, `runAsGroup: <socketGroup>` | The socket is `0660` to the agent's `--socket-gid`. |
| Nothing else | No capability (`drop: [ALL]`), no privilege escalation, a read-only root and no service account token. |

The runner container gets neither the mount nor the group, except in
host-health ([above](#reading-the-socket-from-a-runner)). A namespace that
enforces the Pod Security `baseline` level refuses `hostPath`, so the run's
namespace must allow it, as it must for any test that declares `hostPaths`.
The agent's `--socket-gid` and the profile's `socketGroup` must match. Both
default to `2001`: the shipped DaemonSet passes `--socket-gid=2001`, the chart
installs the agent with `nodeAgent.enabled=true` and passes
`nodeAgent.socketGroup` (default `2001`), and `socketGroup` defaults to `2001`.
A site that changes one changes both. `hack/chart` fails if the shipped
defaults disagree.

The sidecar's whole message must fit the kubelet's 4096-byte cap on a
termination message. It holds one value per `node*` metric, folded across
every device, so its size does not grow with the device count. Today's full
set fits uncompressed, and the message is gzipped when it would not. If even
that does not fit, the sidecar reports the window as truncated. The operator
then merges nothing and writes the reason into the test's result message, as
it does for every window it does not merge.

## A lock-up as run evidence: nodeUncleanStops

A node that hard-locks mid-test takes its runner, its window and the agent
down with it. What survives is the agent's persisted sample, which has no
clean stop, and the next boot's new boot id. The agent turns each such pair
into an **unclean stop** and keeps a bounded record of them (the last 16) in
its state file, carried from boot to boot. `GET /v1/snapshot` serves it as
`boots`, beside `previousBoot` with that boot's last kernel records.

The operator passes the run's start to every window sidecar (`--since`). A
window opened with a start reports one more metric, `nodeUncleanStops`: how
many boots of this node ended without a clean stop since the run began. Each
window reports the whole run so far, so once a node has come back from a
lock-up every later test carries it. A profile gates it like any `node*`
metric:

```yaml
thresholds:
  - metric: nodeUncleanStops
    comparison: Equal
    value: "0"
```

A stop counts when the boot after it began at or after the run's start. A
node that was already down when the run started and came back during it is
counted too, because the record cannot place the stop more exactly.

**Omitted, never zero.** The count is reported only when the record covers
the whole run. It is omitted, and a gate on it fails closed, when:

- the kernel's boot id is unreadable, so a reboot cannot be told from an
  agent restart;
- the record began after the run started: a new install, or a state file
  that was lost or does not parse;
- more than 16 stops overflowed the record past the run's start;
- the window was opened without a start (`burnin agent window` with no
  `--since`).

The reason is in the sidecar's log. `burnin run` never reports this metric:
it cannot outlive a reboot, so a gate on it fails closed there.

The record assumes the agent runs on every boot, as both installs above do.
It cannot see a crash during a boot the agent did not run in, or one after
the agent was stopped by hand: a stop on SIGTERM is recorded as clean.

## Not yet

This is part of #647. Each item below is a follow-up:

- **A run of in-process NVML on NVIDIA hardware.** The reader is in place
  ([above](#in-process-nvml)), the DaemonSet asks the container toolkit for
  `libnvidia-ml`, and the `gpu.*` node-telemetry fields read NVML through a
  cache ([docs/node-telemetry.md](node-telemetry.md)). None of this has run
  on NVIDIA hardware yet.

The implementation language is settled: the decision record
([docs/dev/adr-implementation-language.md](dev/adr-implementation-language.md),
#902) keeps the operator and this agent in Go. The socket API and the
`Snapshot` and `WindowResult` schemas are the contract any later rewrite of a
host-level component keeps.
