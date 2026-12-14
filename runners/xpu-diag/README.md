# `xpu-diag` runner — Intel XPU Manager diagnostics

> **UNVERIFIED.** This runner has never executed against a real Intel Data
> Center GPU. Nobody on this project has one. It exists as the code
> deliverable of a spike (#172) whose written recommendation is
> [docs/dev/spike-intel-xpu-manager.md](../../docs/dev/spike-intel-xpu-manager.md)
> — read that first. No default image is registered for the `xpu-diag`
> `TestKind` (`pkg/runnerimages` deliberately carries none), no tag has ever
> been published, and nothing in this repository points a sample or a profile
> at it. A `BurnInTest` naming this kind fails at plan time unless
> `spec.runner.image` is set explicitly — the existing, intended behaviour for
> a kind with source but no verified default.

Runner image for the `xpu-diag` [`TestKind`](../../api/v1alpha1/burnintest_types.go).
It wraps Intel XPU Manager's diagnostic suite — `xpu-smi diag -d <id> -l <level> -j`
— and translates its JSON into the burn-in runner contract: `key=value` metrics
on stdout, then one marker line, then an exit code. It fills the same role for
Intel that `dcgm-diag` fills for NVIDIA: the vendor's own opinion about whether
a part is healthy, translated into a verdict.

## The exit-code trap this runner exists to avoid

`xpu-smi diag`'s own **process exit code does not encode whether any
diagnostic component passed or failed.** Verified by reading the CLI's own
source (`cli/src/comlet_base.h`'s `setExitCodeByJson`, `cli/src/comlet_diagnostic.cpp`'s
success path) at the `v1.3.x` line: the exit code reflects only a MACHINERY
failure — a bad `-d`/`-l` argument, a task that never started — carried in the
JSON's own top-level `errno` field. A component reporting FAIL inside a
successfully-run diagnostic changes nothing about the process's own exit
status. Issue #172 named this risk up front by analogy with `dcgmi diag`
exiting 226 on a mere warning; here the shape of the trap is the opposite
direction — trusting `$?` would silently report `Pass` for hardware that
genuinely failed.

This runner therefore never reads `$?`. It parses the JSON itself
(`decide.go`) and decides the verdict from `component_list[].result` and
`component_list[].finished`, which is real, sourced behaviour from the
vendor's own code — not from a hardware capture, since none exists yet.

## Output contract

| Result | Marker on stdout | Exit |
|--------|------------------|------|
| Pass | `XPU_DIAG_PASS: <reason>` | 0 |
| Fail | `XPU_DIAG_FAIL: <reason>` | 1 |
| Unjudged | `XPU_DIAG_ERROR: <reason>` | 3 |

There is **no Skip path**. `xpum_diag_task_result_t` (the vendor's own
component-result enum) has exactly three values — `UNKNOWN`, `PASS`, `FAIL` —
with no "not applicable to this hardware" state the way DCGM's diagnostic has.
Inventing an `XPU_DIAG_SKIP` marker here would mean this runner declaring a
distinction the vendor's own API does not offer, which is exactly the kind of
unearned positive declaration this project's runners are not allowed to make.
A `component_type` the wrapper does not expect, or a component that never
finishes, is reported `Error` (unjudged) rather than guessed at.

A component that reports `finished: false`, or `finished: true` with
`result: UNKNOWN` (the enum's zero value), is **never** read as a pass. Both
are folded into `Error`: the diagnostic asked the question and got no usable
answer, and only a `FAIL` anywhere in the component list makes this a `Fail`
result at all — see `decide.go`'s `decide()` for the full logic and why each
branch is there.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `BURNIN_XPU_SMI_BIN` | `/usr/local/bin/xpu-smi` | path to the binary |
| `BURNIN_XPU_DEVICE_ID` | `0` | the `-d` argument |
| `BURNIN_XPU_DIAG_LEVEL` | `1` | the `-l` argument (1/2/3) |
| `BURNIN_DURATION_SECONDS` | 600s | a soft deadline on the whole invocation |
| `BURNIN_XPU_UMD_DIRS` | unset | colon-separated directories that REPLACE the default system library directories when the runner checks for the Level Zero user-mode libraries after a failed run (`LD_LIBRARY_PATH` is always searched first). Exists so a host test can stage a scratch directory; leave unset in a pod |

There is **no duration-derived level selection** the way `dcgm-diag` has one.
`dcgm-diag`'s README states measured per-level time budgets from real DCGM
runs on real hardware; this runner has no equivalent measurement to state, and
inventing one would be exactly the "test asserting output you imagined"
mistake `docs/dev/new-testkind-playbook.md` warns against. `BURNIN_DURATION_SECONDS`
here only bounds worst-case runtime; it does not choose the level.

## Multi-device

**Single device only, today.** `xpu-smi diag` targets one `-d <deviceId>` per
invocation — unlike `dcgmi diag`, which enumerates every device on the node
itself — so a genuine Node-scope verdict (every accelerator, gated on the
worst) needs this wrapper to discover every device (`xpu-smi discovery -j`)
and loop, folding to the worst result. That conversion is deferred rather than
guessed at, because the discovery JSON's shape has not been verified against
real output either. See `runners/devicefold_test.go`'s PENDING entry for this
directory.

## Licensing

Intel XPU Manager is **MIT**-licensed (verified against `LICENSE.md` at the
`v1.3.8` tag, and against the GitHub API's own licence classification). The
build dependencies compiled from source for this image — `grpc`, `metee`,
`igsc` — are all **Apache-2.0**. The user-mode stack shipped in the image is
all **MIT**: the Level Zero loader (`oneapi-src/level-zero`, `LICENSE`), the
Level Zero GPU driver (`intel/compute-runtime`, GitHub licence API: MIT), the
Intel Graphics Compiler (`LICENSE.md`: MIT; its `NOTICES.txt`, which covers
the LLVM and Khronos code inside it, ships beside it) and the GMM library
(`LICENSE.md`: MIT). `libz` and `libzstd` are copied unmodified from Debian
13 because the compiler links them. None of this is NVIDIA- or AMD-licensed,
none is a non-redistributable vendor binary the way DCGM's are, and none is
copyleft — which is why this Dockerfile builds `xpu-smi` from source and ships
it, unlike `dcgm-diag`, which cannot. Every licence text is in the image under
`/usr/share/licenses/intel-umd/`, with `VERSIONS.txt` recording the exact
builds.

**Why this compute-runtime build and not Intel's apt repository.** The
packages in Intel's apt repository (`repositories.intel.com/gpu/ubuntu`) for
the same driver generation depend on `libnl-3-200` and `libnl-route-3-200`
(LGPL-2.1). Taking them would add a copyleft library to a runner image, which
`CLAUDE.md` makes a maintainer decision, not an implementation detail. The
GitHub release used here (below) has no such dependency. If the hardware step
shows the node needs the apt-repository build, that decision comes first.

See [docs/dev/spike-intel-xpu-manager.md](../../docs/dev/spike-intel-xpu-manager.md)
point 1 for the full licensing investigation this section summarizes.

## Level Zero user-mode driver

**This image carries its own Level Zero GPU driver. Nothing injects one.**
The original draft assumed the host supplies it, by analogy with
`libcuda.so.1` and the NVIDIA Container Toolkit. That analogy is wrong for
Intel, confirmed against Intel's own documentation:

- Intel's Kubernetes GPU device plugin exposes device files only. Its README
  says that user-space APIs differ between kernel drivers (KMDs), "so care
  should be taken to ensure that User Space Drivers (UMDs) within containers
  match KMDs used on the nodes they run", and its own demo image installs
  `intel-opencl-icd` inside the image
  (<https://github.com/intel/intel-device-plugins-for-kubernetes/blob/main/cmd/gpu_plugin/README.md>,
  section "KMD and UMD";
  <https://github.com/intel/intel-device-plugins-for-kubernetes/blob/main/demo/intel-opencl-icd/Dockerfile>).
- The Level Zero loader finds the GPU driver by name, `libze_intel_gpu.so.1`,
  in `LD_LIBRARY_PATH` and then a fixed list of system library directories —
  nothing else supplies it
  (<https://github.com/oneapi-src/level-zero/blob/master/source/loader/linux/driver_discovery_lin.cpp>).
- Intel's compute-runtime ships it as the package `libze-intel-gpu1`; a Level
  Zero application links the loader, never the driver
  (<https://github.com/intel/compute-runtime/blob/master/README.md>).

So without it `zeInit` fails and `xpu-smi` sees no device. The `umd` stage of
the Dockerfile installs one pinned set, every file checked against a recorded
SHA-256 (the compute-runtime and GMM checksums are the ones Intel publishes in
the release's `ww44.sum`, the IGC one is in the IGC release notes):

| Component | Version | Source |
|---|---|---|
| Level Zero GPU driver (`libze-intel-gpu1`) | 26.44.40734.8 | `intel/compute-runtime` release 26.44.40734.8 |
| Intel Graphics Compiler (`intel-igc-core-2`) | 2.43.9 | `intel/intel-graphics-compiler` v2.43.9 |
| GMM library (`libigdgmm12`) | 22.10.2 | same compute-runtime release |
| Level Zero loader (`libze1`) | 1.34.0 | `oneapi-src/level-zero` v1.34.0 |

The compute-runtime release notes name the IGC, GMM and loader versions it was
built against; the set above is those, not the newest of each.

**Matching the node's kernel driver.** The plugin README's table: Flex and Max
series on the out-of-tree `i915` DKMS driver take their UMD from Intel's
repository; upstream `i915` takes the distro's; `xe` (Battlemage and newer)
takes the distro's or Intel's, with compute defaulting to `xe` support since
compute-runtime 24.13. The release pinned here builds both the upstream-`i915`
and the `xe` paths (`shared/source/os_interface/linux/` holds both ioctl
helpers, and the `xe_hpc_core` sources cover Ponte Vecchio). What is NOT
established without a node:

- whether this default build drives the **out-of-tree `i915`** that Intel's
  Max and Flex documentation installs: the plugin README lists a non-default
  build option (`NEO_ENABLE_I915_PRELIM_DETECTION`) for that kernel driver in
  its compute row, and compute-runtime's own README no longer lists Ponte
  Vecchio under its supported platforms;
- which kernel driver the target node actually runs.

Both are answered by the first run on the hardware step below. The loader,
driver, compiler and GMM libraries land in `/usr/lib/x86_64-linux-gnu`, which
the glibc and Level Zero search paths both cover; the Dockerfile fails the
build if `ldd` finds any of the four with an unresolved dependency.

**If `zeInit` fails the runner says so.** When `xpu-smi diag` produces no
usable result and one of `libze_loader.so.1`, `libze_intel_gpu.so.1`,
`libigc.so.2` or `libigdgmm.so.12` is not on the search path, the marker is
`XPU_DIAG_ERROR: zeInit cannot succeed: ... <library> (<package>) ...` and the
exit code is 3 — never 1, because a missing library is a statement about the
image, not the hardware. If the libraries are present and `xpu-smi` itself
reports a `zeInit` failure, the reason says the driver may not match the
node's kernel driver, or that no `/dev/dri` render node was granted. If
neither applies the original reason is reported unchanged: a present stack is
never blamed for a device problem. What `xpu-smi` prints for a `zeInit`
failure has not been captured, so that last match is on Level Zero's own
names (`zeInit`, `ZE_RESULT_ERROR_UNINITIALIZED`, and two sibling result
codes) and is best effort. Covered on a host by `umd_test.go` and three
`xpu-diag` cases in `runners/conformance_matrix_test.go`.

## Build

This image is **amd64-only**: Intel Data Center GPU hosts are x86_64, and the
Dockerfile's Level Zero `.deb` URLs and CMake installer are amd64-specific —
same reasoning as this repository's ROCm runners, for a third vendor. Build
for the real target platform explicitly:

```sh
docker build --platform linux/amd64 -t xpu-diag:local runners/xpu-diag
```

See the spike report (point 4) for exactly what has and has not been verified
about this build as of the commit that added this file, and CI's own
runner-images matrix, which builds it natively on an amd64 host the moment
this directory is touched by a PR — the same way every other runner here is
verified.

## Expected values for the first hardware run (#474)

From Intel's published specifications, so the first capture can be checked
against something other than itself. None of these is a gate.

| Part | PCI ID (`8086:`) | Memory | Bandwidth | Power | Host link |
|---|---|---|---|---|---|
| Data Center GPU Max 1550 | `0bd5` | 128 GB HBM2e | 3276.8 GB/s | TDP 600 W | PCIe Gen 5 x16 |
| Data Center GPU Max 1100 | `0bda` | 48 GB HBM2e | 1228.8 GB/s (see below) | TDP 300 W | PCIe Gen 5 x16 |
| Data Center GPU Flex 170 | `56c0` | 16 GB GDDR6 | 576 GB/s | TBP 150 W | PCIe 4.0 x16 |
| Data Center GPU Flex 140 | `56c1` | 12 GB GDDR6 | 336 GB/s | TBP 75 W | PCIe 4.0 x8 |

Sources: the intel.com specification pages
(`https://www.intel.com/content/www/us/en/products/sku/<n>/.../specifications.html`,
SKUs 232873, 232876, 230019 and 230020), and the kernel's
`include/drm/intel/pciids.h` (`INTEL_PVC_IDS` holds `0bd5` and `0bda`,
`INTEL_ATS_M150_IDS` `56c0` and `56c2`, `INTEL_ATS_M75_IDS` `56c1`). A Max 1100
datasheet is quoted elsewhere at 1.6 TB/s; that figure could not be confirmed
from the PDF, so the lower ark figure is the one to compare against. Intel
publishes the Max 1550's Xe Link rate (53 Gbps) but no link count, so Xe Link
bandwidth has no expected value yet.

`xpu-smi --singletest` IDs, from the XPU Manager user guide
(`doc/smi_user_guide.md` in github.com/intel/xpumanager): 1 Computation,
2 Memory Error, 3 Memory Bandwidth, 4 Media Codec, 5 PCIe Bandwidth, 6 Power,
7 Computation functional, 8 Media Codec functional, 9 Xe Link Throughput. The
guide gives no per-level test list, so what levels 1-3 run comes from the
capture.

**The runtime linking assumption is probably wrong in a cluster.** Intel's GPU
device plugin (`cmd/gpu_plugin/README.md` in intel/intel-device-plugins-for-kubernetes)
exposes only the `/dev/dri` nodes and expects the user-mode driver to be in
the image ("UMDs within containers match KMDs used on the nodes"); unlike the
NVIDIA Container Toolkit, nothing injects `libze_intel_gpu.so.1`. The Level
Zero loader finds that library on `LD_LIBRARY_PATH` and then a fixed list of
system library directories (`source/loader/linux/driver_discovery_lin.cpp` in
oneapi-src/level-zero). So the first run should expect `xpu-smi` to find no
driver, and the likely fix is to install the GPU user-mode driver in the image.
That stays a hardware question: which driver version matches the node's kernel
driver is exactly what the run has to show.

## Still unverified

Everything past "it builds":

- The actual `xpu-smi diag -j` JSON shape, on a real device — this runner's
  parsing logic is checked against the vendor's documented C API header
  (`xpum_structs.h`), not against captured output.
- Whether the image's runtime linking is correct at all. The Dockerfile now
  carries the Level Zero loader and GPU driver and checks their `ldd`
  closure at build time, but nobody has run `xpu-smi` against them on a node:
  does `zeInit` succeed, with which kernel driver, and does the default
  compute-runtime build drive Max and Flex? The live step is below.
- Per-level timing, so duration-derived level selection (like `dcgm-diag` has)
  could be added honestly instead of guessed at.
- Multi-device folding (see above).
- Skip semantics, if the vendor's API turns out to offer a way to distinguish
  "not applicable" from "unknown" that this investigation did not find.

None of these are fixable from a laptop. They need an Intel Data Center GPU —
tracked as [#474](https://github.com/baldwinSPC/glimmer-burnin/issues/474).

## Hardware step: Level Zero driver (#474)

One Intel Max or Flex node with the Intel GPU device plugin, about an hour (an estimate, not a measurement),
read-only apart from running the image. No node is touched beyond running the
pod.

1. Record the node's kernel driver: `readlink /sys/class/drm/renderD*/device/driver`
   (the last path element is `i915` or `xe`), and `uname -r`. Note whether
   `i915` is Intel's out-of-tree DKMS build (`modinfo i915 | grep -i -E 'version|intree'`).
2. Build `runners/xpu-diag` and run it as a pod requesting one device through
   the plugin (`gpu.intel.com/i915` or `gpu.intel.com/xe`), with
   `BURNIN_XPU_DIAG_LEVEL=1`.
3. Pass: the pod does not report `zeInit cannot succeed` or `zeInit failed`,
   `xpu-smi discovery -j` in the same pod lists the device, and the run
   reaches a `XPU_DIAG_PASS` or `XPU_DIAG_FAIL` verdict. The build log also
   prints the `ldd` closure of each driver library, which should be saved with
   the captures.
4. If it reports no device or `zeInit` fails with the libraries present, the
   UMD does not match this node's kernel driver. Record steps 1 and the exact
   output, and take the Intel-repository build for the node's driver
   generation — after the licence decision in "Licensing" above — then
   re-run.
