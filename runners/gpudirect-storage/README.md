# `gpudirect-storage` runner — the NVMe-to-GPU path nothing else soaks

Runner image for the `gpudirect-storage` [`TestKind`](../../pkg/contract/vocabulary.go) (#944).

Storage-heavy training nodes load data and checkpoints over GPUDirect Storage
(GDS): DMA between NVMe (local or NVMe-oF) and GPU memory with no bounce
through host RAM. `disk-io` measures the drive from the host; nothing measured
the direct path. This runner writes a file from GPU memory to NVMe and reads it
back into GPU memory through cuFile, verifies every word end to end, and
reports each device's floor.

**UNVERIFIED.** Neither the image nor the cuFile path has been built or run on
real hardware. No tag may be published before both have happened
(`docs/dev/new-testkind-playbook.md` §9), and the parser test waits for a real
capture (§3).

## Licence analysis: why the image ships no cuFile

`CLAUDE.md` forbids NVIDIA-licensed redistributable libraries in runner images.

| library | licence | in the image? |
|---|---|---|
| `libcufile.so`, `libcufile_rdma.so` (cuFile) | NVIDIA CUDA Toolkit EULA, closed source. Listed in the EULA's Attachment A ("NVIDIA CUDA File IO Libraries and Header": `cufile.h`, `libcufile.so`, `libcufile_rdma.so` and the static variants) as **redistributable** — the PyPI wheel `nvidia-cufile-cu12` is tagged `LicenseRef-NVIDIA-Proprietary` and carries the same EULA | **No.** It is exactly the category the rule forbids. Redistributable under NVIDIA's terms is not the same as permitted here |
| `cufile.h` | the same EULA | Build stage only, like `cuda_runtime.h`. Not copied into the final image, not reproduced in this repository |
| `nvidia-fs.ko` | open source ([NVIDIA/gds-nvidia-fs](https://github.com/NVIDIA/gds-nvidia-fs): an MIT-style `LICENSE`, and `MODULE_LICENSE("GPL v2")` to the kernel) | No. It is a host kernel module. This project neither ships nor links it, and reaches its device nodes only through libcufile |
| hipFile (AMD's equivalent: "AMD Infinity Storage") | MIT (ROCm licence table; `projects/hipfile/LICENSE.md` in ROCm/rocm-systems) | Not used by this runner. MIT is on the allow-list, so a future `gpudirect-storage-rocm` *could* ship it in its image. See below |

So the runner uses the **host's** library through a mount, the way the
device plugin and the NVIDIA Container Toolkit already supply `libcuda.so.1`:

- The binary is compiled against `cufile.h` and **`dlopen()`s** the host's
  `libcufile.so.0` from `GDS_LIBCUFILE` (default `/host/cufile/libcufile.so.0`),
  a directory the BurnInTest mounts read-only through `spec.runner.hostPaths`.
  The NVIDIA Container Toolkit does not inject libcufile, so the mount is
  required. Nothing is linked: there is no `-lcufile`.
- The Dockerfile's `ldd` guard refuses `libcufile` alongside
  `libcuda`/`libcudart`/`libnv`, and `runners/gpudirectstorage_test.go` fails CI
  if the guard stops naming it, if the Dockerfile links or copies a cuFile
  artefact, or if the source stops `dlopen()`ing.
- A missing or unloadable library is an **Error** naming the path, not a skip.

### The ROCm equivalent

hipFile is AMD's counterpart: MIT-licensed and delivered as part of TheRock.
The documented release this was checked against is 0.6.0. It needs a kernel
built with `CONFIG_PCI_P2PDMA=y`, and like cuFile it **falls back to POSIX I/O
automatically** when the direct path is unavailable. A ROCm sibling would
therefore need the same refusal this runner makes (its `ais-check` and
fastpath reporting are the starting point). It is not in this change: no AMD
GDS-class hardware is available to this project, and hipFile's early-access
status makes it a separate decision. The licence is not the obstacle.

## What a pass claims

On every device the pod was allocated, every complete pass:

1. filled a GPU buffer with a pattern keyed by seed, pass, device and word
   index;
2. wrote it to a file on `GDS_PATH` with `cuFileWrite`, then `fdatasync`;
3. read it back with `cuFileRead` into a **different**, poisoned GPU buffer;
4. found every word correct with a GPU verify kernel (`gdsMiscompares`), **and**
5. found every word correct with an independent host `O_DIRECT` read of the
   same file that shares nothing with cuFile but the file (`gdsHostMiscompares`).

Step 5 is what makes the check end to end. A path that agrees with itself but
puts blocks in the wrong place, or never reaches the media, fails here. Because
the pattern is keyed by pass and device, stale data from the previous pass and
another device's file also read back wrong.

## No fallback, ever

cuFile's **compatibility mode** routes a transfer through a host bounce
buffer. That measures `memcpy`, and it would certify a direct path that is not
there. The runner refuses that route at every layer, always with exit 3 and the
reason:

| check | refusal |
|---|---|
| `CUFILE_FORCE_COMPAT_MODE` set in the environment | Error |
| before `cuFileDriverOpen`: `allow_compat_mode` and `force_compat_mode` are set false (`cuFileSetParameterBool`, where the host's library has it) | — |
| `cuFileDriverOpen` fails (no nvidia-fs, no P2PDMA, no device nodes) | Error |
| after open, the driver still reports `allow_compat_mode` (an older library, or a `cufile.json` that overrides it) | Error: set `properties.allow_compat_mode=false` |
| the library reports `force_compat_mode` | Error |
| the driver reports none of NVMe, NVMe-oF, NVMe P2PDMA | Error |
| `cuFileHandleRegister` refuses the file (a filesystem, mount or device cuFile cannot serve directly) | Error |
| `cuFileBufRegister` fails (BAR1 too small for `GDS_SIZE_MB`) | Error |

## Exit codes

```
exit 0  GPUDIRECT_STORAGE_PASS            every device clean
exit 1  GPUDIRECT_STORAGE_FAIL: <why>     a miscompare (GPU or host side) or an EIO — measured;
                                          or ExpectedHardwareAbsent (below)
exit 2  GPUDIRECT_STORAGE_SKIP: <why>     no accelerator allocated (device_fold.h's plan)
exit 3  GPUDIRECT_STORAGE_ERROR: <why>    no direct path, no libcufile, no space, configuration, driver error
```

`ExpectedHardwareAbsent`: a Fail before anything runs when the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches.

A miscompare or EIO found before something else cut a device short is still a
Fail: a finding is never lost to an interruption. A device with no complete
pass and no finding is an Error.

## Host requirements

- GPUDirect Storage on the host: the `nvidia-fs` module, or a kernel and driver
  using PCI P2PDMA, and the CUDA toolkit's `libcufile.so.0`.
- `/dev/nvidia-fs*` in the pod where nvidia-fs is used. The image sets
  `NVIDIA_GDS=enabled` so the NVIDIA Container Toolkit can inject them. A
  `hostPaths` mount alone makes a device visible but grants no device-cgroup
  rule (#302, #480), so without the toolkit the pod also needs
  `privileged: true`.
- A read-write `hostPaths` directory on the NVMe or NVMe-oF filesystem to test,
  named in `GDS_PATH`. A directory on a filesystem cuFile cannot serve directly
  is refused at `cuFileHandleRegister`.
- The host's CUDA library directory mounted read-only at `/host/cufile`, or
  `GDS_LIBCUFILE` naming the file.

`config/samples/gpudirect-storage.yaml` has all of these.

## What it writes

One file per device, `GDS_PATH/.glimmer-gpudirect-storage-<pid>-<device>`. It
is created with `O_EXCL`, so a leftover is a refusal and never an overwrite.
It is removed on every exit path. The run is refused unless
`devices × GDS_SIZE_MB` fits with 2 GiB still free (disk-io's rule).

## Environment

| variable | default | meaning |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 300 | window, divided per device under `sequential`; the first pass always completes |
| `GDS_PATH` | none (Error) | directory on the filesystem under test |
| `GDS_LIBCUFILE` | `/host/cufile/libcufile.so.0` | the host's libcufile, as mounted. Must be absolute: it is loaded from where it was mounted, never searched for |
| `GDS_SIZE_MB` | 1024 | file size per device. Two GPU buffers of this size are registered with cuFile |
| `GDS_IO_KB` | 1024 | size of one `cuFileRead`/`cuFileWrite`. A multiple of 4, at most 16384 |
| `GDS_SEED` | 0x6D5 | pattern seed |
| `GDS_INJECT_FAULTS` | 0 | self-test: flip bit 0 of N words in the file after the first write. Both checks must then find N. Not a verdict |
| `BURNIN_DEVICE_CONCURRENCY` | `sequential` | the devices share the storage, so `all` measures each device's *share*, which makes it a contention test |

## Metrics

Over complete passes, folded across devices to the worst:

| key (stdout) | canonical | fold |
|---|---|---|
| `gds_write_bandwidth_gbs` | `gdsWriteBandwidthGBs` | slowest pass, slowest device (includes `fdatasync`) |
| `gds_read_bandwidth_gbs` | `gdsReadBandwidthGBs` | slowest pass, slowest device; names `worstDeviceIndex` |
| `gds_write_latency_us`, `gds_read_latency_us` | `gdsWriteLatencyUs`, `gdsReadLatencyUs` | worst per-transfer mean |
| `gds_write_p99_latency_us`, `gds_read_p99_latency_us` | `gdsWriteP99LatencyUs`, `gdsReadP99LatencyUs` | worst p99 |
| `gds_miscompares` | `gdsMiscompares` | sum |
| `gds_host_miscompares` | `gdsHostMiscompares` | sum |
| `gds_io_errors` | `gdsIoErrors` | sum over **every** device, including one whose pass the EIO ended |
| `gds_verified_gb` | `gdsVerifiedGB` | sum |
| `gds_passes` | `gdsPasses` | fewest |

Labels: `gds_backends`, `gds_nvfs_version`, `cufile_version`, and on a fault,
`gds_first_fault_device`, `gds_first_fault_offset` and `gds_first_fault_side`
(`gpu` or `host`).

Gate the three fault counters at `Equal 0` from day one. Do not set a bandwidth
or latency floor from a datasheet: pin it from the fleet's measured baseline,
as for disk-io.

## Hardware verification (needs-hardware)

Before a tag, on a GDS-capable node:

1. A clean run passes, and `gds_backends` names the backend the host uses.
2. With `allow_compat_mode: true` in the host's `cufile.json` and a library too
   old for `cuFileSetParameterBool`, the run is an Error, not a pass.
3. With nvidia-fs unloaded (or `/dev/nvidia-fs*` absent), the run is an Error
   at `cuFileDriverOpen`.
4. `GDS_PATH` on tmpfs or overlay is an Error at `cuFileHandleRegister`.
5. `GDS_INJECT_FAULTS=5` fails with `gds_miscompares=5` and
   `gds_host_miscompares=5`.
6. Capture stdout for the parser test.
