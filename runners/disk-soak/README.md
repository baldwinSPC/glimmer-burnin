# disk-soak

A sustained, **verified** storage load for the whole test window (#760). It
writes a file of its own under a declared directory, fsyncs it, reads it back
with the page cache bypassed and compares every block with what that pass
wrote — then does it again until the window ends. `disk-io` measures throughput
once; this finds the drive that slows down, or returns stale or corrupt data,
once its controller is warm.

Every 8-byte word of every block depends on the pass, the block and the word, so
a block the device failed to write (the previous pass's data), a block written to
the wrong place and a flipped bit all read back wrong. The pattern is never zero,
so a compressing layer cannot shrink the traffic away.

It is meant to run inside a mixed-load stage beside a GPU soak, `cpu-soak` and
`memory-stress` — see `config/samples/mixed-load-stage.yaml`.

## What it writes, and where

`disk-io`'s rules, unchanged (`soaksafety.go`):

1. **No declared path, no test.** Without `DISK_SOAK_PATH` it skips; there is no
   default, because a default would load the container's overlay and call it
   the node's disk. The path must be absolute and reach the pod through
   `spec.runner.hostPaths` with `readOnly: false`.
2. **One file, which it created.** `.burnin-disk-soak.tmp`, opened `O_EXCL` on the
   first pass; a leftover is refused (exit 3), never overwritten or deleted.
   Later passes reopen the file this run created, and it is removed on exit.
3. **Headroom.** The file must fit with 2 GiB to spare.
4. **It reads only what it wrote.**

No `O_DIRECT` on the platform is a skip: a soak through the page cache would
load memory, not the device.

A target that is not on a block device is refused (exit 3) before the file is
created, by `disk-io`'s filesystem check (`fsbacking.go`, byte-identical in
both runners): tmpfs, ramfs, overlay, any filesystem on an anonymous device
(NFS, FUSE, …; btrfs, ZFS and bcachefs excepted), and a filesystem over a
zram or brd RAM disk, and a loop device unless its backing file is on a real
disk (fail closed: a backing file that cannot be followed is refused, and a
loop device over a block device is refused naming that device). btrfs and ZFS
on a loop device are not detected and are soaked. Since Linux 6.6 tmpfs accepts `O_DIRECT`, so the open no
longer refuses it; without the check a soak there verifies RAM for the whole
window and reports a healthy disk. See `disk-io`'s README for the table.

## Contract

| exit | marker | meaning |
|---|---|---|
| 0 | `DISK_SOAK_PASS` | every complete pass wrote and verified |
| 1 | `DISK_SOAK_FAIL: …` | an I/O error after the device was reached, or a block read back wrong |
| 2 | `DISK_SOAK_SKIP: …` | no declared path, or no `O_DIRECT` |
| 3 | `DISK_SOAK_ERROR: …` | refused (a RAM-backed or non-block target, leftover file, no headroom, a relative `DISK_SOAK_PATH`, a `DISK_SOAK_BLOCK_KB` that is not a multiple of 4 KiB or exceeds `DISK_SOAK_SIZE_MB`), an open failure, or no complete pass fit the window |

### Metrics

| metric | meaning |
|---|---|
| `diskSoakVerifyErrors` | blocks that read back wrong; always emitted |
| `ioErrors` | I/O errors; always emitted |
| `diskSoakPasses` | complete write-and-verify passes |
| `diskSoakWriteFloorMBs`, `diskSoakReadFloorMBs` | the slowest complete pass each way, decimal MB/s; omitted when no pass completed |
| `diskIoPath` | the directory soaked (evidence) |
| `elapsedS` | wall-clock seconds |

A pass the deadline cuts short is neither counted nor timed.

## Environment

| variable | default | |
|---|---|---|
| `DISK_SOAK_PATH` | — | required; absolute |
| `DISK_SOAK_SIZE_MB` | 1024 | bytes per pass; larger than the drive's own cache |
| `DISK_SOAK_BLOCK_KB` | 1024 | I/O size; a multiple of 4 KiB |
| `BURNIN_DURATION_SECONDS` | 600 | the soak window |

A value that is not a positive whole number is not refused: the runner logs it
and uses the default.

## Licensing

Standard library only, enforced by `passes_test.go` and `GOPROXY=off` in the
Dockerfile. fio, IOR and elbencho are GPL.

## Status

In tree, unpublished, not yet run on hardware. `pkg/runnerimages` lists it in
`WithoutDefault`, so a test must name its own image. Before a pin: verify on a
real drive that `O_DIRECT` bypasses the cache (as #242 did for `disk-io`), the
leftover refusal, and cleanup.
