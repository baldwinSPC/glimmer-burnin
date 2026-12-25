# disk-io

Sequential throughput and operation latency against a site-declared path, with
the page cache bypassed.

Storage is the subsystem this suite otherwise never touches, and on an AI node it
is not a minor one. Checkpoint writes, dataset streaming and shared-filesystem
reads are where a training run stalls when the NVMe underneath it is degrading —
and a drive with a thermal-throttling controller or rising media errors passes
every other test this operator runs.

## What it writes, and where

This is the one runner in the suite that can destroy the thing it measures, so
the rules are stated before anything else. All four defaults fall towards
"cannot lose data".

1. **No invented path.** There is no default directory — not `/tmp`, not
   `/var`, nothing. `DISK_IO_PATH` names where to measure and always wins. When
   it is unset the runner may only *find* directories, never guess: it joins
   `/proc/self/mountinfo` (what this pod has mounted, which is what
   `spec.runner.hostPaths` exposed) with `/sys/block/nvme*` and uses one
   read-write directory per local NVMe namespace. The container's overlay
   root, the kubelet's own bind mounts (`/etc`, `/var/lib/kubelet`, ...), read-only
   mounts and non-NVMe disks never match. With nothing found the runner
   **skips**. It never writes to a device, only a file it creates inside a mounted
   filesystem.

2. **It writes one file, which it created.** `O_EXCL`, so an existing file is
   never opened and never truncated. A leftover from a crashed run becomes a
   refusal, not an overwrite of something that might not be ours. The file is
   removed on every exit path, including the failures.

3. **It leaves headroom.** The run is refused unless the write fits with 2 GiB
   still free afterwards. A write sized to fill the filesystem destroys nothing
   directly and takes the node down anyway — a full volume stops scheduling, and
   a burn-in that causes that has damaged the fleet while measuring it.

4. **It reads back what it wrote.** The read measurement never touches site
   data, so pointing this at a directory holding a dataset measures the device
   without reading a byte of the dataset.

   The read also **verifies** it. The data is seeded pseudo-random, stamped per
   block with the run's seed and the block's index, and the read recomputes and
   compares every block. A byte flipped on the storage path, a block returned from
   the wrong offset, or data left by an earlier run is a failed drive (exit 1,
   counted in `ioErrors`), not a pass. The time spent comparing is excluded from
   the read bandwidth.

What is deliberately **not** offered is a read-only mode over existing files. It
sounds safer and is worse: the measurement would depend on whatever happens to
be lying in the directory — file sizes, extents, page-cache residency — so two
nodes with identical hardware would report different numbers, and a slow node
could not be told from an unlucky layout.

## O_DIRECT, or nothing

The page cache is bypassed, and there is **no fallback to buffered I/O**.

A 1 GiB buffered write on a node with 128 GiB of RAM measures `memcpy`. The
numbers come back enormous, they look like a very healthy NVMe, and a failing
drive is certified. Refusing to answer is the only honest response, and which
refusal depends on why:

- a **non-Linux platform** has no `O_DIRECT` at all, so the runner **skips**
  (`DISK_IO_SKIP`) before touching anything;
- a **target that is not on a block device** is an **Error** (exit 3), refused
  before a byte is written: the declared directory is the wrong place, which is
  a configuration fault, not evidence that this node's disks are outside
  acceptance. See below.

### RAM-backed and non-block targets are refused by type, not by the open

This runner used to rely on the `O_DIRECT` open failing on tmpfs. **Since Linux
6.6 tmpfs accepts `O_DIRECT`**, and on a 6.8 kernel a tmpfs target *passed* at
RAM speed (9.4M random-read IOPS) — memory certified as a drive. So before
measuring, the runner identifies the target with `statfs` and the directory's
device number (`fsbacking.go`) and refuses, with `DISK_IO_ERROR` and nothing
measured:

| target | why |
|---|---|
| tmpfs (and devtmpfs), ramfs | memory |
| overlay | a container filesystem, possibly over tmpfs; a hostPath of the node's disk is never one |
| any filesystem on an anonymous device (major 0): NFS, FUSE, 9p, CIFS, hugetlbfs, … | no block device behind it on this node |
| a filesystem over a `zram*` or `ram*` (brd) block device | memory with a block device's name; detected through `/sys/dev/block` when readable |
| a filesystem on a loop device whose backing file is on any of the above, on another loop device, or cannot be resolved | the loop device is only as much a disk as the file behind it; followed through `/sys/block/loopN/loop/backing_file` |
| a filesystem on a loop device whose backing is a block device rather than a file (`losetup /dev/loop0 /dev/nvme0n1p3`) | not followed; the refusal names the block device, so measure it by mounting it directly |
| a target whose filesystem cannot be identified at all | refused rather than measured on trust |

btrfs, ZFS and bcachefs give their mounts anonymous device numbers by design
and are block-backed, so they are measured. A filesystem this does not name
but that sits on a real block device (ext4, xfs, f2fs, LVM, md) is measured.
A loop device whose backing file is on a real block device is measured. The
backing path is the kernel's, in the node's mount namespace: when the
container cannot see it (or it was deleted), the target is refused rather than
guessed at — mount the node's disk directly through `spec.runner.hostPaths`
instead. Not followed:

- a device-mapper or md device stacked on a loop device;
- btrfs or ZFS on a loop device. Their mounts carry anonymous device numbers
  (major 0), so the loop device underneath is never seen: the target is
  measured as btrfs or ZFS, whatever the loop device's backing file sits on.

## Contract

```
exit 0                            the device was measured
exit 1                            an I/O error: the device was reached and it failed
exit 2  DISK_IO_SKIP: <reason>    does not apply to this node
exit 3  DISK_IO_ERROR: <reason>   machinery, including a refused write
```

An I/O error mid-run is a **Fail**, not an Error — the device was reached and it
failed, which is a verdict about the part. A refused write (no space, a leftover
file, a bad block size) is an **Error**: nothing was measured.

### Metrics

| Metric | Meaning |
|---|---|
| `writeBandwidthMBs` | sequential write, decimal MB/s, **fsync inside the window** |
| `readBandwidthMBs` | sequential read of the file just written |
| `ioLatencyUs` | mean per-operation latency across both directions |
| `p99LatencyUs` | 99th percentile, nearest-rank — a value an operation really took |
| `ioErrors` | I/O errors during the run: write, read, read-back mismatches and random-read failures, summed |
| `diskIoPath` | the directories measured (evidence) |
| `randReadIops`, `randReadP99LatencyUs`, `randReadQueueDepth` | the 4 KiB random-read pass |

### Steady state

A 1 GiB write lands in the drive's cache and is over before the controller
warms. The write is cut into one-second windows and the **last third** of them is
summarised: `writeSteadyStateMBs` is its mean and `writeSteadyStateCov` its
coefficient of variation (0.1 is 10%). Both are absent for a write shorter than
six whole seconds. Use `DISK_IO_FILL_PCT` with a duration long enough to fill the
drive's cache to get a figure that describes the drive and not the cache.

The random-read p99 comes from a two-tier histogram: 1 µs resolution to 20 ms,
100 µs to 2 s, and the slowest read seen beyond that. A tail is therefore always
reported, never dropped, and can only be overstated.

### NVMe health

For every local PCIe NVMe controller the runner reads the SMART / Health log,
the firmware revision and the temperature, before and after the measurement:

| Metric | Meaning |
|---|---|
| `nvmeSmartDrives` | controllers whose SMART log was read (evidence for the rest) |
| `nvmeCriticalWarning` | critical-warning bitmask, ORed over drives and both readings. Gate at 0 |
| `nvmeMediaErrorsDelta` | media errors recorded during the run. Gate at 0 |
| `nvmeMediaErrors` | lifetime media errors, summed (history, evidence) |
| `nvmeTempC` | hottest composite temperature seen |
| `nvmeWearPct` / `nvmeAvailableSparePct` | highest percentage used / lowest available spare |
| `nvmeUnsafeShutdowns`, `nvmeErrorLogEntries`, `nvmeFirmwareRevisions` | evidence |

**Unreadable is absent, never zero.** The firmware and temperature come from sysfs
and hwmon and need no privilege. The SMART log is an NVMe admin command, issued
with the passthrough ioctl on `/dev/nvmeN`; it needs `CAP_SYS_ADMIN` and the
device node in the pod, and `RunnerSpec.capabilities` intentionally permits
only `SYSLOG`, not `SYS_ADMIN` (for unprivileged NVMe SMART in a cluster, use
`host-health` with `spec.nodeAgent`).
Without them the log fields are absent, and a node-level figure is absent unless
**every** controller supplied it, so one unreadable drive cannot be hidden behind
its healthy neighbour. A node with no NVMe controller makes no privileged call.
`nvmeSmartDrives` says how many were read; compare it with `nvmeCount`.

A direction that moved no bytes emits **nothing** for itself rather than a zero:
a zero MB/s is a measurement nobody took, and a floor gate on it would fail a
node for a run that never started. `ioErrors=0` is the opposite case and is
emitted whenever the run reached the device and counted none, which is what a
gate of `ioErrors Equal 0` needs to see to pass a healthy node. A run that
stopped before writing a byte (the free-space reserve refusal, a leftover file,
an open that failed) reached nothing, so it emits no `ioErrors`, no NVMe health
and no kernel-log counters, only `diskIoPath` and the `DISK_IO_ERROR` marker.
With several directories, `ioErrors` is omitted if any of them never reached
the device, unless the others already counted errors.

`p99LatencyUs` is the metric worth having. A drive whose mean is fine and whose
p99 is 40× the mean is a drive that stalls a training step, and a mean alone
hides exactly that.

## Environment

| Variable | Default | Meaning |
|---|---|---|
| `DISK_IO_PATH` | discovered | absolute directory mounted via `spec.runner.hostPaths`. A comma-separated list measures each in turn, with an equal share of the duration, and reports the worst of them |
| `DISK_IO_SIZE_MB` | 1024 | bytes written, before the free-space check |
| `DISK_IO_FILL_PCT` | — | sustained mode: write this percentage (1-90) of the free space **above the 2 GiB reserve**, per directory, instead of `DISK_IO_SIZE_MB`. Raise `BURNIN_DURATION_SECONDS` to match, or the write stops at the deadline |
| `DISK_IO_BLOCK_KB` | 1024 | must be a multiple of 4 KiB, the `O_DIRECT` alignment |
| `BURNIN_DURATION_SECONDS` | 120 | caps the run; a slow device writes less than `DISK_IO_SIZE_MB` |

Host access is through `spec.runner.hostPaths` and nothing else. A test that
declares no mounts gets a pod with no volumes, and this runner then skips.

## Licensing

**No third-party component at all**, and that is a licensing decision rather
than a minimalist one: fio, IOR and elbencho are all GPL, and a copyleft
dependency would make this project unpublishable. The measurement is a
standard-library Go program.

Enforced twice rather than remembered: `metricnames_test.go` fails `make test`
if any non-test source imports a path outside the standard library, and the
image builds with `GOPROXY=off` so a dependency cannot be fetched at all.

## Status

**Published at v0.1.2** (initially verified at `v0.1.0` on a real Samsung
MZALC4T0HBL1 NVMe over ext4, #242). The check that matters — does O_DIRECT actually bypass the page
cache — was proven definitively: two O_DIRECT reads of a file stayed in the
7.1-8.7 GB/s range, then an immediately-following BUFFERED read of the SAME
file (page cache genuinely cold, since O_DIRECT never touched it) measured
only 1.1 GB/s before a second buffered read jumped to 7.1 GB/s once the cache
warmed — the textbook cache-bypass signature, and independent confirmation
that the runner's own reported numbers (~6.0 GB/s write, ~6.5 GB/s read) are
real device throughput. Also confirmed: no `DISK_IO_PATH` produces a declared
Skip (exit 2); a leftover file refuses rather than overwrites (exit 3,
contents intact byte-for-byte); `ioErrors` stays 0; `p99LatencyUs` reads
meaningfully above `ioLatencyUs` (500us vs 167us).

Not yet verified on real hardware: the free-space refusal against an
actually-near-full volume, cleanup after a SIGKILL mid-write, a non-4KiB-
multiple block size being refused, and the filesystem refusal above re-run on
a real tmpfs, overlay and zram target on a 6.6+ kernel (the finding that
prompted it came from a 6.8 kernel, where tmpfs passed). See #242.

## Random reads (#545)

After the sequential passes, the runner issues 4 KiB direct reads at uniformly
random aligned offsets in the file it wrote, `DISK_IO_RANDREAD_DEPTH` (default
32) in flight, for whatever time the sequential read left. It reports
`randReadIops`, `randReadP99LatencyUs` (1 µs resolution, from a histogram;
absent rather than clamped when the tail passes 20 ms) and
`randReadQueueDepth`. A short ramp is issued but not counted.

**These numbers are this runner's, not fio's.** Goroutines each issuing a
blocking `pread` stand in for fio's libaio queue, because fio is GPL and cannot
ship here, and they cost more per read. On a DGX Spark's Samsung
MZALC4T0HBL1, this runner measured 177,860 IOPS with a p99 of 392 µs, where fio
on the same drive model is reported at 505k to 530k IOPS with a p99 of 82 to
87 µs. Pin a floor from this runner's own baseline (`burnin baseline promote`),
never from a fio figure.
