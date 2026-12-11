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

> **UNVERIFIED on hardware.** Nobody on this project has run `rvs` on a part
> through this wrapper. The decision logic is tested against fixtures built
> from RVS's *documented* result schema, not captured output (see
> [Unverified](#unverified)). The image is not published and
> `pkg/runnerimages` has no default for it, so a `BurnInTest` of this kind must
> name `spec.runner.image`.

> **This image does not contain RVS.** It contains our Apache-2.0 wrapper and
> nothing else. RVS is supplied by the site; see
> [Supplying RVS](#supplying-rvs) and [Licensing](#licensing) for why.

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
| 2 `medium` | + `mem`, `babel` | device memory test (walking-ones, moving inversions, …); BabelStream bandwidth | ~26 min |
| 3 `long` | + `pebb` | PCIe host-to-device bandwidth | ~31 min |

\* **Unmeasured.** These are upper-bound guesses used to derive a level from a
duration and to size the runner's own timeout. They are replaced by measured
figures after the first hardware run.

`gpup` is added to **every** run, whatever was asked: it is the device roster.
Each per-device module's results are held against the devices `gpup` listed, so
one GPU that went quiet is a coverage gap, not a pass carried by the others.

Modules can also be named directly with `BURNIN_RVS_MODULES`
(`gpup, peqt, mem, babel, pebb, pbqt, gst, iet, tst`). Three are never in a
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
and it is the most important table here: **three modules print `"pass": "true"`
unconditionally**.

| Module | Class | `pass` is | Source (rocm-7.2.4) |
|--------|-------|-----------|---------------------|
| `peqt` | verdict | every capability regex matched | `peqt.so/src/action.cpp:316` |
| `mem` | verdict | `errors == 0`; a record saying pass with errors is a contradiction → `Error` | `mem.so/src/rvs_memworker.cpp:136` |
| `gst`, `iet`, `tst` | verdict | the target was met within tolerance; an `err` key marks a run that could not finish | `gst.so/src/gst_worker.cpp:369`, `tst.so/src/tst_worker.cpp:331` |
| `gpup` | roster | no `pass` at all; it only says which devices RVS saw | schema |
| `babel` | measure | **constant `"true"`** | `babel.so/src/rvs_stress.cpp:316` |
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
| `BURNIN_RVS_BIN` | `rvs` | Path to the binary |
| `BURNIN_RVS_KFD_PATH` | `/dev/kfd` | The device node the pre-flight check looks for |

The generated config uses the parameter blocks RVS ships as its own examples
(`rvs/conf/{mem,babel,pebb_single,pbqt_single,peqt_single,gpup_single,tst_single}.conf`
and the GST/IET examples in `docs/ug1main.md`), trimmed, not tuned. `peqt` asserts
only `kernel_driver: ^amdgpu$`; link speed and width are properties of the
platform, so a profile that wants them supplies a site config.

## Supplying RVS

The image ships no RVS, so one of these is required. Without it the runner prints
its metrics, says why, and exits `3` (**unjudged**).

**1. Build a site image (the supported route).** The wrapper is a static binary
and the Dockerfile's `RUNTIME_IMAGE` build arg replaces the base, so a site that
already builds a ROCm image with RVS in it adds the wrapper to that image:

```sh
docker build --build-arg RUNTIME_IMAGE=registry.example.com/site-rocm-rvs:7.2.4 \
  -t registry.example.com/site-rvs-diag:dev runners/rvs-diag
```

Install RVS into that base from AMD's `rocm-validation-suite` package in a ROCm
apt/yum repository, or from the tarball the upstream README documents
(`amdrocm7-rvs-…-Linux.tar.gz`, extracted into `$ROCM_PATH/extras-7`), or build
it from source. `rvs` must be on `PATH` (the image prepends `/opt/rocm/bin`).
The resulting image carries libpci (GPL-2.0-or-later) and the NCSA-licensed `mem`
module: it is **for the site's own use and must not be published or
redistributed from this project**.

**2. Copy RVS out of the site's image at run time**, with `spec.runner.prepare`
(the same mechanism `dcgm-diag` documents), onto the published wrapper image:

```yaml
spec:
  runner:
    prepare:
      - image: registry.example.com/site-rocm-rvs:7.2.4
        copyFrom: /opt/rocm
        mountPath: /opt/rocm
```

This is **not verified** and needs care: the wrapper's base is distroless, which
has neither `libpci` nor a ROCm-matching userland, so RVS would also need its
shared-library dependencies copied. Route 1 does not have this problem.

Either way the pod needs the devices, declared under `spec.runner.hostPaths`
(`/dev/kfd` and `/dev/dri`, type `CharDevice`), and a uid that can open them:

```yaml
spec:
  kind: rvs-diag
  durationSeconds: 3600
  runner:
    image: registry.example.com/site-rvs-diag:dev
    hostPaths:
      - {path: /dev/kfd, mountPath: /dev/kfd, readOnly: false, type: CharDevice}
      - {path: /dev/dri, mountPath: /dev/dri, readOnly: false, type: Directory}
    env:
      - {name: BURNIN_RVS_LEVEL, value: "2"}
  resources:
    limits:
      amd.com/gpu: 1
```

(See `docs/vendors/amd.md` for the AMD node requirements; if the cluster's device
plugin already injects the device nodes, drop the `hostPaths`.)

## Licensing

**Verdict: RVS is MIT, and it still cannot be bundled.**

- **RVS itself is MIT.** `LICENSE` at `rocm-7.2.4`
  (`bbbb2699dd534bce6cbf7bb8be7baf1a866937d6`) is the MIT License, "Copyright (c)
  2018-2025 Advanced Micro Devices, Inc.", and GitHub's licence API classifies the
  repository `MIT`. The Dockerfile re-reads `LICENSE` on every build.
- **Every RVS build links libpci, GPL-2.0-or-later (pciutils).**
  `rvs/CMakeLists.txt` puts `libpci.so` in `PROJECT_LINK_LIBS`, `rvslib` compiles
  `src/pci_caps.cpp` into every module, and the upstream packages declare a
  runtime dependency on `libpci3`. There is no option to build without it. This is
  the same finding that pins `ib-write-bw`'s perftest below v4.5 (see `NOTICE`),
  and the policy ("a GPL library may not ship in an image this project
  publishes") gives the same answer.
- **The `mem` module is rocm_memtest, University of Illinois/NCSA licence**
  (`mem.so/README.md`) — permissive, but not on `hack/licenses-allowed.txt`.
- RVS also needs a matching ROCm userland (HIP, rocBLAS, amd_smi) that the
  distroless base does not have.

So the image is the wrapper alone, like `dcgm-diag`'s. The first two facts are
re-asserted at build time as a **tripwire**: if upstream stops linking libpci or
the `mem` module changes licence, the build fails and says to re-read this
section, so the decision does not outlive its premises. The tripwire is not a
promise that bundling becomes acceptable — it is a prompt to look.

## Build

```sh
docker build -t glimmer-burnin-rvs-diag:dev .
```

Build args: `RVS_REF` (`rocm-7.2.4`), `RVS_SHA`, `RVS_REPO`, `GO_IMAGE`,
`RUNTIME_IMAGE`. `RVS_SHA` is the **peeled** commit of an annotated tag
(`git ls-remote https://github.com/ROCm/ROCmValidationSuite 'refs/tags/rocm-7.2.4^{}'`),
not the tag object's id (`fe54196e…`). The clone is for the assertions only and
nothing from it is shipped.

The build asserts, besides the pin: the `LICENSE` is still MIT; the libpci/NCSA
tripwire above; and that **every key the reader depends on appears in RVS's own
result schema** (`docs/schemas/<module>.schema`) at the pinned commit — the
analogue of `dcgm-diag`'s field-id check. A key renamed upstream fails the build
instead of reading as "no measurement" on a fleet.

The wrapper is a `CGO_ENABLED=0` Go binary and every stage is
`--platform=$BUILDPLATFORM`, so both `linux/amd64` and `linux/arm64` cross-compile
natively. AMD parts pair with x86 hosts, so only amd64 matters in practice.

## Unverified

Everything above about what RVS prints is read from upstream's documentation and
source at `rocm-7.2.4`, and checked only against fixtures constructed from them
(`testdata/`; the provenance is in `result_test.go`). Specifically not known:

- The real JSON a part produces: whether `pass` is lower-case `"true"`/`"false"`
  everywhere (the sources write lower case; the user guide's text lines say
  `TRUE`), what `throughput` looks like (number? with a unit?), and whether `babel`
  and `pbqt` records carry `gpu_id`.
- Whether `gpup` writes a `properties` object for every device on an APU.
- Whether `mem`, `babel` and `pebb` complete on a 40-CU APU with shared LPDDR5X,
  and in how long — the nominal budgets are guesses.
- Whether a `peqt` run with `kernel_driver: ^amdgpu$` passes on such a part.
- What RVS exits with on each failure path beyond what the source shows.

**To close it:** on an AMD node with RVS installed, run each of levels 1–3 and the
stress modules with `rvs -c <generated conf> -j out.json` and keep `out.json`,
stdout and stderr; write the parser test and the gateable throughput metrics
against those captures; record the real budgets; then, and only then, consider a
published tag. Until then this kind has no default image.
