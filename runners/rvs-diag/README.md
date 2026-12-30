# `rvs-diag` runner — AMD ROCm Validation Suite

Runner image for the `rvs-diag` [`TestKind`](../../pkg/contract/vocabulary.go).
It wraps AMD's ROCm Validation Suite — `rvs -c <config> -j <file>` — and
translates RVS's JSON result document into the burn-in runner contract:
`key=value` metrics on stdout, then one marker line, then an exit code.

RVS is the vendor's own opinion about whether a part is healthy, in the role
[`dcgm-diag`](../dcgm-diag/README.md) fills for NVIDIA. This runner does not
second-guess it; it decides only how RVS's answer maps onto a verdict, and that
mapping is where the care is. The structure, the verdict ladder and the metric
style follow `dcgm-diag` deliberately.

> **Partly verified on hardware.** gfx1151 APU runs (see
> [Measured on gfx1151](#measured-on-gfx1151)): `gpup`, `peqt`, `mem`, `pebb` and
> `gst` complete and read correctly (`mem` with gfx1151 added to RVS's offload
> list, which this image does). Nothing is verified on an
> Instinct or discrete Radeon part (see [Unverified](#unverified)). The image is
> not published and `pkg/runnerimages` has no default for it, so a `BurnInTest`
> of this kind must name `spec.runner.image`.

> **This image contains RVS**, built from source at a pinned upstream commit
> (`rocm-7.2.4`) on the ROCm 7.2.4 userland, next to our Apache-2.0 wrapper.
> Nothing has to be supplied by the site. See [Licensing](#licensing) for what
> that carries, and [Using a site-supplied RVS](#using-a-site-supplied-rvs) for
> the override.

## The workload

RVS has its own `-r 1..5` levels, but they select per-platform config files
under `conf/<platform>/levels/`, and the platform comes from a PCI device-id
table (`gpu_dev_map` in `src/gpu_util.cpp`) that holds only Instinct parts. On a
Radeon or APU part `rvs -r` finds no platform and has nothing to run. So the
levels here are this runner's own, built from modules that need no per-SKU
target:

| Level | Modules | What it checks | Nominal budget* |
|-------|---------|----------------|-----------------|
| 1 `short` | `gpup`, `peqt` | RVS can enumerate the devices; the `amdgpu` driver is bound | ~1 min |
| 2 `medium` | + `mem` | device memory test (walking-ones, moving inversions, …) | ~21 min |
| 3 `long` | + `pebb` | PCIe host-to-device bandwidth | ~26 min |

\* **Unmeasured.** These are upper-bound guesses used to derive a level from a
duration and to size the runner's own timeout. They are replaced by measured
figures after the first hardware run.

`gpup` is added to **every** run, whatever was asked: it is the device roster.
Each per-device module's results are held against the devices `gpup` listed, so
one GPU that went quiet is a coverage gap, not a pass carried by the others.

RVS's `babel` (BabelStream) module is not in this image (see
[Licensing](#licensing)); device-memory bandwidth comes from
[`memory-bw-rocm`](../memory-bw-rocm/).

Modules can also be named directly with `BURNIN_RVS_MODULES`
(`gpup, peqt, mem, pebb, pbqt, gst, iet, tst`). Three are never in a
level, on purpose:

- `gst` (GPU GEMM stress), `iet` (power stress) and `tst` (thermal stress) need a
  **target** — GFLOPS, watts, a temperature — that is a fact about the part. RVS
  ships targets for the Instinct and discrete Radeon parts it knows and none for
  an RDNA3.5 APU, and this runner will not invent one. Naming one of them without
  its target is refused before any device is touched.
- `pbqt` (peer-to-peer) has no peers on a single-device node and writes no
  records there, which would make every single-GPU run an Error.

`rcqt` and the deprecated `gm`, `pesm`, `smqt` are not offered: RVS documents no
JSON result schema for them, and a wrapper that cannot read a module's answer
can only guess it.

The runner imposes its own deadline at `BURNIN_DURATION_SECONDS`. An explicit
level is never downgraded to fit; a level that does not fit ends as a legible
`Error`.

## Output contract

| Result | Marker on stdout | Exit |
|--------|------------------|------|
| Pass | `RVS_DIAG_PASS` | 0 |
| Fail | `RVS_DIAG_FAIL: <reason>` | 1 |
| Unjudged | `RVS_DIAG_ERROR: <reason>` | 3 |

**There is no exit 2 and no `RVS_DIAG_SKIP`.** A skip has to be a positively
established fact about the part. The only "unsupported GPU" message RVS has
belongs to the `-r` platform path this runner cannot use, and "no devices listed"
is exactly what a pod without `/dev/kfd` also produces — declaring that "not
applicable" would certify a node nobody measured. Everything that stopped the
measurement is an Error, and an Error is visible and retried. A profile that does
not want this kind on a non-AMD node should select it by vendor
(`spec.runner.imagesByVendor`), not rely on a skip.

Metrics are printed **before** the marker on every path.

### Metrics

| Runner key | Canonical | Meaning |
|------------|-----------|---------|
| `tests_failed` | `diagTestsFailed` | Modules that reported a failure. A **count**, not a verdict |
| `tests_run` / `tests_errored` / `tests_not_run` | `testsRun`, … | Modules that produced records / ended unjudged / wrote nothing at all |
| `devices_visible` | `devicesVisible` | Devices `gpup` listed. Omitted when none |
| `device_memory_errors` | `deviceMemoryErrors` | `mem`'s error count summed over devices. Registered; **omitted** unless every `mem` record carried a readable count, so a gate on it fails closed on a run that did not measure |
| `diag_level` / `diag_level_source` | `diagLevel`, `diagLevelSource` | Which level ran; `explicit`, `derived`, or `modules` (then `diag_level` is absent: no level ran) |
| `diag_tests` / `diag_modules` | `diagTests`, `diagModules` | The modules asked for, and `module=pass\|fail\|error` for each |
| `diag_config` | `diagConfig` | `generated` or `site` |
| `rvs_version`, `rvs_exit_code`, `elapsed_s`, `diag_timeout_s` | `rvsVersion`, `rvsExitCode`, `elapsedS`, `diagTimeoutS` | Provenance |

No throughput or GFLOPS figure is emitted as a gateable number yet. RVS's JSON
carries them as strings whose unit and format nobody here has seen on a real run
(`"throughput"` is documented only as `type: string`), and a number parsed from a
format we have not observed is exactly the "test passing against output we
imagined" the playbook forbids. It waits for the capture.

## How a verdict is reached

**RVS's process exit code is not the verdict.** `docs/cli.md` documents it as
"0 if OK, non-zero otherwise", and in the default mode the executor returns 0 even
when an action's own run reports an error (`rvsexec_do_yaml.cpp` logs it and
falls through to `return 0`). A failed module and a passed one can both exit 0.
The verdict comes from the result document alone.

RVS writes the document to the path after `-j`, as it goes, closing the braces at
the end — so a run that was killed leaves invalid JSON, which is not a result.

In order, because the order *is* the policy:

1. **Timed out** → `Error`. A diagnostic cut short cannot be read as a pass.
2. **`rvs` cannot be executed, or `/dev/kfd` is not visible** → `Error`, with the
   fix in the message. Never a skip: the absence of a tool or a mount says nothing
   about the hardware.
3. **No result file, or one that is not a JSON object** → `Error`, carrying the
   tool's own first line of output.
4. **Any module failed** → `Fail`. Partial coverage does not erase an observed
   fault, so this outranks 5.
5. **Any requested module is unjudged** → `Error`: it wrote no records, a record
   has an `err` key, a record's `pass` is not `true`/`false`, or a device `gpup`
   listed has no record. *A module that wrote nothing is never a pass.*
6. **RVS exited non-zero over an all-pass document** → `Error`. A contradiction
   is not evidence of health.
7. Otherwise → `Pass`.

### What `pass` means, module by module

This is read from the module sources at the pinned commit, not the user guide,
and it is the most important table here: **two of the measuring modules print `"pass": "true"`
unconditionally**.

| Module | Class | `pass` is | Source (rocm-7.2.4) |
|--------|-------|-----------|---------------------|
| `peqt` | verdict | every capability regex matched | `peqt.so/src/action.cpp:316` |
| `mem` | verdict | `errors == 0`; a record saying pass with errors is a contradiction → `Error` | `mem.so/src/rvs_memworker.cpp:136` |
| `gst`, `iet`, `tst` | verdict | the target was met within tolerance; an `err` key marks a run that could not finish | `gst.so/src/gst_worker.cpp:369`, `tst.so/src/tst_worker.cpp:331` |
| `gpup` | roster | no `pass` at all; it only says which devices RVS saw | schema |
| `pebb` | measure | **constant `"true"`** | `pebb.so/src/action.cpp:409` |
| `pbqt` | measure | **constant `"true"`** | `pbqt.so/src/action.cpp:268` |

A *measure* module can never be a `Fail`: its `pass` carries no information, and
what counts as a good bandwidth is the profile's decision, not the wrapper's. It
is a `Pass` only when it produced a parseable number for every record
(`"NA"` is not one) — i.e. "the benchmark ran and measured something". Gate the
figure itself in a profile once the capture says what it looks like.

## Configuration

| Variable | Default | Purpose |
|----------|---------|---------|
| `BURNIN_DURATION_SECONDS` | *(set by the operator)* | Bounds the run; derives the level |
| `BURNIN_RVS_LEVEL` | *(derived)* | `1`–`3` or `short`/`medium`/`long` |
| `BURNIN_RVS_MODULES` | *(unset)* | Comma-separated modules instead of a level. Mutually exclusive with `BURNIN_RVS_LEVEL` |
| `BURNIN_RVS_GST_TARGET_GFLOPS` | *(unset)* | Required when `gst` is named |
| `BURNIN_RVS_IET_TARGET_POWER_W` | *(unset)* | Required when `iet` is named |
| `BURNIN_RVS_TST_TARGET_TEMP_C`, `BURNIN_RVS_TST_THROTTLE_TEMP_C` | *(unset)* | Both required when `tst` is named |
| `BURNIN_RVS_STRESS_SECONDS` | `120` | Duration of each stress module's own run (min 10) |
| `BURNIN_RVS_CONFIG` | *(unset)* | A site-written RVS config, passed as `-c`. Requires `BURNIN_RVS_MODULES` naming the modules it runs, so there is a list to hold the results against |
| `BURNIN_RVS_BIN` | `rvs` | The RVS binary; `rvs` resolves to the bundled `/opt/rocm/bin/rvs`. See [Using a site-supplied RVS](#using-a-site-supplied-rvs) |
| `BURNIN_RVS_KFD_PATH` | `/dev/kfd` | The device node the pre-flight check looks for |
| `BURNIN_RVS_KFD_TOPOLOGY` | `/sys/class/kfd/kfd/topology/nodes` | Where each GPU's `gfx_target_version` is read for the `mem` architecture gate (see [Measured on gfx1151](#measured-on-gfx1151)) |

The generated config uses the parameter blocks RVS ships as its own examples
(`rvs/conf/{mem,pebb_single,pbqt_single,peqt_single,gpup_single,tst_single}.conf`
and the GST/IET examples in `docs/ug1main.md`), trimmed, not tuned. `peqt` asserts
only `kernel_driver: ^amdgpu$`; link speed and width are properties of the
platform, so a profile that wants them supplies a site config.

## Running it

The pod needs the devices, declared under `spec.runner.hostPaths` (`/dev/kfd`
and `/dev/dri`) unless the cluster's device plugin injects them, and a uid that
can open them:

```yaml
spec:
  kind: rvs-diag
  durationSeconds: 3600
  runner:
    image: registry.example.com/glimmer-burnin-rvs-diag:dev   # no published tag yet
    hostPaths:
      - {path: /dev/kfd, mountPath: /dev/kfd, readOnly: false, type: CharDevice}
      - {path: /dev/dri, mountPath: /dev/dri, readOnly: false, type: Directory}
    env:
      - {name: BURNIN_RVS_LEVEL, value: "2"}
  resources:
    limits:
      amd.com/gpu: 1
```

(See `docs/vendors/amd.md` for the AMD node requirements.)

## Using a site-supplied RVS

The bundled RVS is the default. A site that must run its own build instead
(a different ROCm line, a patched RVS) points `BURNIN_RVS_BIN` at it:

```yaml
    env:
      - {name: BURNIN_RVS_BIN, value: /site-rocm/bin/rvs}
```

and mounts that tree with `spec.runner.hostPaths` or copies it in with
`spec.runner.prepare`. That RVS loads its modules relative to its own binary
(`../lib/rvs/`, `../share/rocm-validation-suite/conf/`), so the whole install
tree is needed, and its shared libraries must resolve in this image (the
bundled ROCm 7.2.4 userland, or the site's own on `LD_LIBRARY_PATH`). This
override is **not verified**. If `BURNIN_RVS_BIN` does not resolve, the run is
an `Error`, never a skip.

## Licensing

**Decision: RVS is bundled.** It was first kept out of the image (the site
supplied it, like DCGM for `dcgm-diag`) because of the libpci and NCSA findings
below; the maintainer has since decided to bundle it and accept the
obligations, which this image meets as follows. CLAUDE.md ("Licensing rules")
records the decision and its limits.

| Component | Licence | How it is in the image | Obligation, and how it is met |
|-----------|---------|------------------------|-------------------------------|
| RVS (`rvs`, `librvslib`, modules) | MIT, © Advanced Micro Devices | built from source at `rocm-7.2.4` (`bbbb2699dd534bce6cbf7bb8be7baf1a866937d6`) | notice + licence text: `/usr/share/licenses/rocm-validation-suite/LICENSE-rocm-validation-suite-MIT.txt` |
| `mem` module (rocm_memtest, a cuda_memtest fork) | University of Illinois/NCSA | compiled into `libmem.so` | reproduce the copyright and licence in the documentation: `LICENSE-mem-rocm_memtest-NCSA.txt`, extracted from the pinned source at build time |
| mxDataGenerator | MIT, © Advanced Micro Devices | header-only, fetched by RVS's configure at the commit RVS pins (`12c016dc…`), asserted by the build | `LICENSE-mxDataGenerator-MIT.txt` |
| libpci (pciutils) | **GPL-2.0-or-later** | the Ubuntu archive's unmodified `libpci3`, **dynamically linked** by every RVS binary; not compiled in | source availability: the exact package and source-package version are written to `libpci-SOURCE.txt` at build time, and that source is in the Ubuntu archive; the licence is `/usr/share/doc/libpci3/copyright` |
| ROCm userland (HIP, ROCr, rocBLAS, hipBLASLt, hipRAND, rocRAND, amd_smi, …) and other distro libraries | each package's own (mostly MIT/NCSA) | installed unmodified from `repo.radeon.com/rocm/apt/7.2.4` and the Ubuntu archive | each package's copyright files as dpkg installs them; the full list with versions is `RUNTIME-PACKAGES.txt` |

**`babel` is not shipped.** RVS's `babel` module is BabelStream code (University
of Bristol) under BabelStream's own STREAM-derived, non-OSI licence, and the
maintainer decided not to carry it. Upstream builds it unconditionally, so the
image build deletes `libbabel.so` and its line in `.rvsmodules.config`, and
checks both are gone; the runner refuses `BURNIN_RVS_MODULES=babel`. Device
(HBM) bandwidth is measured by [`memory-bw-rocm`](../memory-bw-rocm/) instead.

How the image keeps this true:

- The runtime packages are **derived**, not hand-listed: the build maps every
  library the shipped RVS binaries resolve to the dpkg package that owns it,
  and the runtime stage installs exactly that set. A new link dependency shows
  up as a new line in `RUNTIME-PACKAGES.txt` (and the build log), not as a
  silent addition.
- Every licence fact above is **re-asserted on every build** from the pinned
  source: RVS's `LICENSE` is MIT, `mem` is Illinois/NCSA, mxDataGenerator is
  the pinned commit and MIT, and
  libpci is still linked. If one changes, the build fails and says to update
  this section and `NOTICE`.
- Only `rvs`, `librvslib`, the module libraries and their `conf/` ship; no RVS
  source, headers or test scripts.

Our own wrapper is Apache-2.0, stdlib-only, and links none of the above: it
runs `rvs` as a separate process.

## Build

```sh
docker build --platform linux/amd64 -t glimmer-burnin-rvs-diag:dev .
```

**linux/amd64 only**: AMD publishes the ROCm devel image and userland for amd64
alone, and every AMD accelerator host is amd64. CI excludes the arm64 leg. The
build is heavy (the ROCm devel image, and RVS's device code for every offload
target upstream lists, plus `RVS_EXTRA_OFFLOAD_ARCHS`).

Build args: `RVS_REF` (`rocm-7.2.4`), `RVS_SHA`, `RVS_REPO`,
`MXDATAGENERATOR_SHA`, `RVS_EXTRA_OFFLOAD_ARCHS` (`gfx1151`; see below), `ROCM_IMAGE` (the ROCm 7.2.4 devel image, pinned by
digest), `ROCM_VERSION` (`7.2.4`, the apt repository the runtime installs
from), `RUNTIME_BASE`, `GO_IMAGE`. `RVS_REF`, `ROCM_IMAGE` and `ROCM_VERSION`
must name the same ROCm release. `RVS_SHA` is the **peeled** commit of an
annotated tag
(`git ls-remote https://github.com/ROCm/ROCmValidationSuite 'refs/tags/rocm-7.2.4^{}'`),
not the tag object's id (`fe54196e…`).

**Not on the shared ROCm line yet.** The `-rocm` runners build on ROCm 7.14;
rvs-diag stays on 7.2.4 because ROCmValidationSuite has published no tag for
7.14, and RVS builds only at a real tag of the same release as its base image.
`runners/rocm_targets_test.go` lists rvs-diag by name and records this hold:
it fails if the image drifts to any third release, if the three args above
disagree, or if the base loses its digest pin. Moving it (#992) means a
`rocm-7.14.x` RVS tag, the shared `ROCM_IMAGE`, the runtime collected from the
devel image instead of apt (apt stops at 7.2.4), and deleting the hold.

Besides the pins and the licence assertions above, the build asserts that
**every key the reader depends on appears in RVS's own result schema**
(`docs/schemas/<module>.schema`) at the pinned commit — the analogue of
`dcgm-diag`'s field-id check. A key renamed upstream fails the build instead of
reading as "no measurement" on a fleet. The final stage then checks that every
shipped RVS binary resolves all its libraries and that the licence files are in
place.

**The offload list.** RVS compiles its own HIP kernels (`mem`'s among them)
only for the targets in one line of the pinned `CMakeLists.txt`,
`set(HCC_CXX_FLAGS ...)`. Upstream's list at `rocm-7.2.4` is gfx803, 900, 906,
908, 90a, 942, 950, 1030, 1100, 1101, 1200 and 1201. The build appends one
`--offload-arch=` per entry of `RVS_EXTRA_OFFLOAD_ARCHS` to that line and
changes nothing else in the source; it refuses an entry upstream already has.
An architecture goes into that argument only after `mem` has run on it with
this image. Then it asserts three things agree: the patched line, the
wrapper's own list (`memOffloadArchs` in `arch.go`, printed by
`--print-offload-archs`), and the code objects actually in the built
`libmem.so`.

## Measured on gfx1151

Two hardware runs on a Ryzen AI Max+ 395 (Radeon 8060S, gfx1151, 40 CUs,
one device), as a non-root uid with the `render` group, the GPU idle before
each module. The first used this image built with upstream's offload list; the
second, the image with gfx1151 appended (`RVS_EXTRA_OFFLOAD_ARCHS`), run as
the bundled RVS so the architecture gate was in force. RVS reports version
`1.3.0`. The `rvs -j` documents are in `testdata/gfx1151/` and
`gfx1151_test.go` reads them.

| Module | Completes | Time | Result |
|--------|-----------|------|--------|
| `gpup` | yes | 0.4 s | one device, `properties` present, `gfx_target_version` 110501 |
| `peqt` (level 1) | yes | 0.3 s with `gpup` | `kernel_driver` amdgpu, pass |
| `pebb` | yes | 5 s | one record, `throughput` `"49.979 GBps"` (a number with a unit) |
| `gst` | yes | 126 s | target 1000 (hand-set), `gflops` 2977 sgemm, pass |
| `mem`, upstream's list | **no** | < 1 s | rvs segfaults (exit 139): HIP finds no gfx1151 code object |
| `mem`, gfx1151 added | yes | 108 s with `gpup` | default config: all 11 tests pass, 0 errors (memory stress 81 s, bit fade 20 s) |

With gfx1151 added, the other modules were rerun with the new image and still
pass: `gpup` 1 s; `pebb` 5 s, `throughput` `"52.664 GBps"`; `gst` 126 s, target
1000, `gflops` 2912.

What the run established:

- **A document with more than one action is not the documented shape.** RVS
  writes the `{"version":…,"<module>":{` header once, keyed by the first
  action's module, appends every later action inside it by action name, and
  closes the braces once per action. So `gpup`+`mem` puts the `mem` records under
  `"gpup"`, followed by surplus `}`. Every run of this runner has at least two
  actions (`gpup` is always added), so before this was read correctly every run
  ended in an Error. The reader now decodes the first JSON value, accepts only
  surplus `}` after it, and attributes each action to its module through the
  config's `name:`/`module:` pairs.
- **`mem` needs RVS's kernels built for the part.** Upstream's offload list
  (`HCC_CXX_FLAGS` in `CMakeLists.txt`) has no gfx1151, and with it `mem`
  segfaults there. The image appends gfx1151 (see
  [The offload list](#build)), and `mem` then completes. The runner reads each
  GPU's architecture from the KFD topology and, with the bundled RVS, refuses a
  plan that includes `mem` on an architecture outside the built list (an Error
  naming the architecture).
- `rvs --version` prints the bare number; `rvs_version` now records it.
- `BURNIN_RVS_MODULES=gpup` on its own is accepted (it used to be refused as
  naming no module).

## Unverified

The rest is still read from upstream's documentation and source at
`rocm-7.2.4`, and checked only against fixtures constructed from them
(`testdata/`; the provenance is in `result_test.go`). Specifically not known:

- Whether `pass` is lower-case `"true"`/`"false"` everywhere (it was on every
  module measured on gfx1151), and whether `pbqt` records carry `gpu_id`.
- `mem` on any part other than gfx1151, and the real budgets of `mem`, `iet` and `tst`.
- Whether `iet` and `tst` run on an RDNA part.
- What RVS exits with on each failure path beyond what the source shows.

**To close it:** on an Instinct or discrete Radeon node, run levels 1–3 and the
stress modules and keep each `rvs -j` document, stdout and stderr; add the
gateable throughput metrics against those captures; record the real budgets;
then, and only then, consider a published tag. Until then this kind has no
default image.
