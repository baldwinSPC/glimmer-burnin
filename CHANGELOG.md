# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/) as far as a `v1alpha1` API allows.

Every entry below comes from a commit subject or from that release's published
notes on GitHub (`gh release view <tag>`); nothing is added from memory. The
numbers in parentheses are pull request or issue numbers in this repository.
Releases are immutable: where a release was later found wrong, the entry says
which release supersedes it rather than rewriting history.

What a release pins, and which Kubernetes versions CI exercised it against, is
in [docs/compatibility.md](docs/compatibility.md). How to upgrade the CRDs is in
[docs/upgrading.md](docs/upgrading.md).

**Maintainers:** a release is not done until its section is here. The test in
`hack/changelog` fails CI if the version the chart pins has no heading below.
When you cut a release, draft the entries with `go run ./hack/changeloggen`,
edit them into `Unreleased`, move that under the new heading, add its compare
link at the bottom, and update the matrix in `docs/compatibility.md`.

## [Unreleased]

## [0.12.2] - 2026-12-24

`dcgm-diag` can start DCGM. In every earlier release the prepare route ended
Error before any diagnostic ran. The operator and the CRD descriptions change; no
field, no manifest and no default runner pin does.

**Read before upgrading.**

- Apply the CRDs: their descriptions changed, and nothing else in them did.
- A `dcgm-diag` test that names your own runner image and prepares
  `/usr/local/dcgm` now gets the operator's `LD_LIBRARY_PATH` in place of the
  image's. Set `LD_LIBRARY_PATH` in `spec.runner.env` to keep your own.
- Coming from v0.12.0 or earlier, read v0.12.1's notes too.

### Fixed

- `dcgm-diag` can start DCGM from the tree `spec.runner.prepare` copies, on
  amd64 and arm64. `dcgmi` and `nv-hostengine` loaded the DCGM image's C library
  under the runner image's loader and died at start, so every such run ended
  Error with "did not become reachable within 30s". No manifest has to change
  (#1263).
  - A prepare step leaves out the source image's own glibc, the files in its
    system library directories only, and its log lists them. A C library
    elsewhere in the image is copied as before.
  - `dcgm-diag` gets `LD_LIBRARY_PATH` naming the library directories under
    `/usr/local/dcgm` when a prepare step is mounted there. Without it `nvvs`,
    which runs every diagnostic, would not have found `libdcgm.so.4`. A value in
    `spec.runner.env` wins.

### Added

- CI starts `nv-hostengine`, `dcgmi`, `nvvs` with each plugin, and the runner
  from a prepared tree in the pinned `dcgm-diag` image, on amd64 and arm64
  (#1263).

### Changed

- `dcgm-diag` reports a host engine that dies at start at once, with the signal
  that ended it. This is runner source: it takes effect in the next published
  image, not in the pinned one (#1263).

### Known issues

- `dcgm-diag` has not run on a GPU with this release. CI starts DCGM on amd64 and
  arm64 without a GPU, so no diagnostic level, driver or CUDA test is covered.
- The default `dcgm-diag` image does not compare the number of GPUs DCGM sees with
  the number the test expects. Read `devices_visible` before you trust a Passed.
  The runner source has the check; no published image has it yet.
- A program that the dynamic loader refuses exits 1, and the operator records that
  as Failed. It says nothing about the hardware (#1284).
- No watched run has Passed on hardware yet.
- A required watch that sets both `runner.image` and `runner.imagesByVendor` is
  not checked on a node with no known vendor (#1277).
- Published with `acknowledge_stale_pins`: these 19 default runner pins were
  built from a commit older than their runner's current source, so a node that
  uses the default image does not run the source this release describes.
  Republishing them is a hardware-verification claim, made one runner at a time,
  and has not been done (#582). `release.yml` checks that this list is exactly
  what `hack/checkpins` reports at the tag.
  - `clockprobe`: pinned `v0.7.1`, built from `b0f4da2ecdad`
  - `clockprobe-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `compute-smoke`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `compute-smoke-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `dcgm-diag`: pinned `v0.7.3`, built from `27bba5c0be19`
  - `disk-io`: pinned `v0.1.2`, built from `7fac78544692`
  - `gemm-sweep`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `gpu-burn`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `gpu-burn-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `gpudirect-rdma`: pinned `v0.6.4`, built from `28ab7849f933`
  - `host-health`: pinned `v0.7.2`, built from `a226248777df`
  - `ib-write-bw`: pinned `v0.6.5`, built from `605e996e11b5`
  - `memory-bw`: pinned `v0.8.0`, built from `b0f4da2ecdad`
  - `memory-bw-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `memory-stress`: pinned `v0.6.2`, built from `1364198fb379`
  - `nccl`: pinned `v0.9.1`, built from `10e3c40a9509`
  - `tcp-baseline`: pinned `v0.1.2`, built from `8c4ab0c33b78`
  - `thermal-soak`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `thermal-soak-rocm`: pinned `v0.1.0`, built from `368e98649b37`

## [0.12.1] - 2026-12-23

A run can no longer end Passed on a fault watch alone, and a required watch that
cannot watch stops the run at the start. Only the operator, the samples and the
documents change since v0.12.0: no CRD, no runner source and no default runner
pin.

**Read before upgrading.**

- Set `spec.runner.image` on the BurnInTest your `spec.faultWatch` names, if it
  names none. A required watch on the default `host-health` image is now refused
  before any pod starts, so the run tests nothing until the image is set. Use the
  image `config/samples/fault-watch.yaml` names, or your own build.
- A run whose required tests all skipped on a node, or whose tests are all
  `required: false`, now ends Error with reason `NoEvidence` when a passing
  required watch used to make it Passed. Read again any earlier Passed from such a
  profile: the watch saw no fault, and no required test measured the node.
- Coming from v0.11.x, read v0.12.0's notes too.

### Fixed

- A passing `spec.faultWatch` no longer counts towards `minimumEvidence`. A node
  whose required tests were all skipped, or whose profile's tests are all
  `required: false`, now ends the run Error with reason `NoEvidence`. With a
  passing required watch, such a run ended Passed in v0.12.0 (#1274).
- A run whose required `spec.faultWatch` cannot watch a target is refused before
  any pod starts: its image does not resolve for the node, or it is the default
  `host-health` image, which has no watch mode. In v0.12.0 such a run tested
  every node, then ended Failed if a required test failed and Error if none did.
  It now ends Error with nothing tested, so a profile whose watch names no image
  finds no bad nodes until `spec.runner.image` is set on the watch's BurnInTest.
  A node with no known vendor is not refused when the watch has
  `runner.imagesByVendor`: its image is picked when the run reaches it (#1275).

### Changed

- `config/samples/fault-watch.yaml` names a published `host-health` image that
  has the watch mode, by digest, where it said `REPLACE-ME`.
- The thermal-cycle samples name the `v0.12.0-unverified` `host-health` and
  `thermal-soak` images, where they named the v0.11.2 ones.

### Known issues

- No watched run has Passed on hardware yet.
- A required watch that sets both `runner.image` and `runner.imagesByVendor` is
  not checked on a node with no known vendor. If that image has no watch mode,
  the run tests every node and then ends Error (#1277).
- Published with `acknowledge_stale_pins`: these 19 default runner pins were
  built from a commit older than their runner's current source, so a node that
  uses the default image does not run the source this release describes.
  Republishing them is a hardware-verification claim, made one runner at a time,
  and has not been done (#582). `release.yml` checks that this list is exactly
  what `hack/checkpins` reports at the tag.
  - `clockprobe`: pinned `v0.7.1`, built from `b0f4da2ecdad`
  - `clockprobe-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `compute-smoke`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `compute-smoke-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `dcgm-diag`: pinned `v0.7.3`, built from `27bba5c0be19`
  - `disk-io`: pinned `v0.1.2`, built from `7fac78544692`
  - `gemm-sweep`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `gpu-burn`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `gpu-burn-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `gpudirect-rdma`: pinned `v0.6.4`, built from `28ab7849f933`
  - `host-health`: pinned `v0.7.2`, built from `a226248777df`
  - `ib-write-bw`: pinned `v0.6.5`, built from `605e996e11b5`
  - `memory-bw`: pinned `v0.8.0`, built from `b0f4da2ecdad`
  - `memory-bw-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `memory-stress`: pinned `v0.6.2`, built from `1364198fb379`
  - `nccl`: pinned `v0.9.1`, built from `10e3c40a9509`
  - `tcp-baseline`: pinned `v0.1.2`, built from `8c4ab0c33b78`
  - `thermal-soak`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `thermal-soak-rocm`: pinned `v0.1.0`, built from `368e98649b37`

## [0.12.0] - 2026-12-23

The run-scoped fault watch now reaches a verdict, and soaks with long logs run to
the end. Cut from `main`: it carries everything merged since v0.11.1, including
what v0.11.2 and v0.11.3 shipped. No default runner pin moves.

**Read before upgrading.**

- Apply the CRDs before the operator. `deadlineGraceSeconds` is the one new
  field; nothing was tightened.
- `spec.faultWatch` needs a `host-health` image that has the watch mode, named in
  the watch test's `runner.image`. The default, v0.7.2, has none: the whole
  profile runs and the run then ends Error. Use
  `ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.11.2-unverified@sha256:a779d1cf4808a3a248cb9bb77eab2fe56dc1f3b674c124d984378fe24ff8fc27`
  or your own build. There is no default for AMD nodes.
- If you used `spec.faultWatch` on v0.11.x, delete the pods labelled
  `burnin.glimmer.ai/fault-watch` whose run has finished. On default
  flags v0.11.x never deleted them, the upgrade does not, and they keep any GPUs
  they requested.
- Expect different verdicts from unchanged profiles in two places. A run with
  `spec.faultWatch` that always ended Error ("no watcher pod ran here") can now
  Pass or Fail on what the watcher saw. An operator run with
  `--cache-owned-only=false` already saw its watchers. There, a clean node that
  Failed on a node-state gate the watch does not read can now Pass (#1239). A
  soak that was killed as `HeartbeatLost` once its log passed 2000 lines now runs
  to a verdict.
- No watched run has Passed on hardware yet.

### Added

- `spec.deadlineGraceSeconds` on a test, and in a profile's entry for one, sets
  how long past its duration a pod may run before it is stopped: 0 to 3600, and
  120 when unset, as before (#1251).
- `config/samples/fault-watch.yaml`, a run watched for faults from its first
  test to its last (#1252).
- `burnin compare --drift` fits one segmented soak across its segments, one
  point per clean attempt from the run's `journal.json`, and `--telemetry`
  takes every segment's telemetry of one soak, keyed `<test>/attempt-<N>`
  (#1240).
- `burnin calibrate --repeat` takes `--shuffle SEED`, which gives each run its
  own reproducible order and records it in the run's `order.txt`, and
  `--settle-seconds N`, a wait between runs (#1240).
- Samples `config/samples/thermal-cycle.yaml` and the destructive
  `config/samples/thermal-cycle-power.yaml` (refused unless the operator runs
  with `--allow-node-cycling=power-cycle`), gated on the cross-segment reference
  metrics (#1240). Both name their `host-health` and `thermal-soak` images: the
  default images do not print the metrics these samples gate.
- The `sxidFatalEvents` metric (Acceptance, Sum); the generic `p2p-link-soak`
  sample gates it `Equal 0` beside `xidFatalEvents` (#1241). No image published
  before v0.12.0 reports it, so a node Fails that sample on an older
  `p2p-link-soak` image.

### Fixed

- A soak whose log outgrows the 2000-line harvest window is read from the
  truncated tail, so its heartbeat no longer freezes and it is no longer killed
  as `HeartbeatLost` (#1237, #1242).
- Fault watchers are listed uncached, so the owned-only pod cache cannot hide
  them (#1232, #1243), and the fault watch no longer gates node-state metrics it
  does not read, which failed a clean node (#1239, #1245). Those metrics
  (`eccUncorrectedLifetime`, `remappedRowsFailure`, `remappedRowsPending`,
  `nvmeCriticalWarning`, `nvmeMediaErrorsDelta`) are not evaluated in the watch
  when they are `RequiredIfMeasurable`; a `Required` one still fails it.

### Changed

These are in runner sources only. No default runner image is republished, so a
node that runs a default pin does not get them until that runner is republished
and its pin moved.

- `nccl` holds Node, Pair and Group ranks to the pod's allocation budget
  (#1241, #1247).
- `p2p-link-soak` fails on a fatal NVSwitch SXid and reports
  `sxid_fatal_count` (#1241); the `gpu-burn`, `power-swing` and `thermal-soak`
  soaks read NVLink health and fail on a fatal NVSwitch SXid (#1249).
- `vram-pattern` stays inside its window and reports on SIGTERM (#1248).
- `host-health` refuses (Error, `NotAllocated`) a node whose GPUs were never
  given to the pod, where it used to fail it (#1244).
- `clockprobe-rocm` carries a gfx1151 hardware capture and tests its parsers
  against it (#1240).
- `disk-io` and `disk-soak` refuse (Error, before any write) a loop device unless
  its backing file is on a disk (#1256).
- `dcgm-diag` reports DCGM's `pulse_test` and `memtest` results as
  `diagPulseTest*` and `diagMemtest*` (#1258), and `BURNIN_DCGM_STATS=1` keeps
  DCGM's stats files as artifacts (#1257). A gate on the new metrics fails every
  node on the default image. Three faults in these are open (#1268).

### Known issues

- Published with `acknowledge_stale_pins`: these 19 default runner pins were
  built from a commit older than their runner's current source, so a node that
  uses the default image does not run the source this release describes.
  Republishing them is a hardware-verification claim, made one runner at a time,
  and has not been done (#582). `release.yml` checks that this list is exactly
  what `hack/checkpins` reports at the tag.
  - `clockprobe`: pinned `v0.7.1`, built from `b0f4da2ecdad`
  - `clockprobe-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `compute-smoke`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `compute-smoke-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `dcgm-diag`: pinned `v0.7.3`, built from `27bba5c0be19`
  - `disk-io`: pinned `v0.1.2`, built from `7fac78544692`
  - `gemm-sweep`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `gpu-burn`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `gpu-burn-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `gpudirect-rdma`: pinned `v0.6.4`, built from `28ab7849f933`
  - `host-health`: pinned `v0.7.2`, built from `a226248777df`
  - `ib-write-bw`: pinned `v0.6.5`, built from `605e996e11b5`
  - `memory-bw`: pinned `v0.8.0`, built from `b0f4da2ecdad`
  - `memory-bw-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `memory-stress`: pinned `v0.6.2`, built from `1364198fb379`
  - `nccl`: pinned `v0.9.1`, built from `10e3c40a9509`
  - `tcp-baseline`: pinned `v0.1.2`, built from `8c4ab0c33b78`
  - `thermal-soak`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `thermal-soak-rocm`: pinned `v0.1.0`, built from `368e98649b37`

## [0.11.3] - 2026-12-22

A patch release on v0.11.2 so that `dcgm-diag`'s prepare step runs. v0.11.3 is
v0.11.2 with that fix only, cut on a branch from v0.11.2: it changes no default
runner pin and no CRD, and carries nothing merged to `main` since v0.11.1.

### Fixed

- A prepare step's initContainer copies with GNU `cp -R -P
  --preserve=mode,timestamps,links` instead of `cp -a`. It runs as the source
  image's root with every capability dropped, so `cp -a` exited 1 on the chown
  it could not do, and copying Ubuntu 22.04's `/usr` out of the DCGM image ended
  `dcgm-diag` in Error (PodInitializing). BusyBox `cp`, which has no
  `--preserve`, keeps `cp -a`. The security context is unchanged (#1263, #1264).

### Known issues

- Published with `acknowledge_stale_pins`: these 19 default runner pins were
  built from a commit older than their runner's current source, so a node that
  uses the default image does not run the source this release describes.
  Republishing them is a hardware-verification claim, made one runner at a time,
  and has not been done (#582). `release.yml` checks that this list is exactly
  what `hack/checkpins` reports at the tag.
  - `clockprobe`: pinned `v0.7.1`, built from `b0f4da2ecdad`
  - `clockprobe-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `compute-smoke`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `compute-smoke-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `dcgm-diag`: pinned `v0.7.3`, built from `27bba5c0be19`
  - `disk-io`: pinned `v0.1.2`, built from `7fac78544692`
  - `gemm-sweep`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `gpu-burn`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `gpu-burn-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `gpudirect-rdma`: pinned `v0.6.4`, built from `28ab7849f933`
  - `host-health`: pinned `v0.7.2`, built from `a226248777df`
  - `ib-write-bw`: pinned `v0.6.5`, built from `605e996e11b5`
  - `memory-bw`: pinned `v0.8.0`, built from `b0f4da2ecdad`
  - `memory-bw-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `memory-stress`: pinned `v0.6.2`, built from `1364198fb379`
  - `nccl`: pinned `v0.9.1`, built from `10e3c40a9509`
  - `tcp-baseline`: pinned `v0.1.2`, built from `8c4ab0c33b78`
  - `thermal-soak`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `thermal-soak-rocm`: pinned `v0.1.0`, built from `368e98649b37`


## [0.11.2] - 2026-12-22

A patch release on v0.11.1 that makes the module fetchable. `go get
github.com/baldwinSPC/glimmer-burnin@v0.11.1` fails, because 100 sysfs fixture
paths under `runners/cpu-bench/testdata` and `runners/fingerprint-probe/testdata`
contain `:`, which the Go module zip format rejects. v0.11.2 is v0.11.1 with
that fix only: it changes no default runner pin, no CRD, and no operator
behaviour.

### Fixed

- The two testdata directories have their own `go.mod`, so the
  colon-named fixtures leave the root module zip. The tests still read the real
  sysfs names from disk. `hack/modzip` runs `golang.org/x/mod/zip.CheckDir` on the
  module root inside `go test ./...`, so a path the module zip rejects fails CI
  (#1261).

### Known issues

- Published with `acknowledge_stale_pins`: these 19 default runner pins were
  built from a commit older than their runner's current source, so a node that
  uses the default image does not run the source this release describes.
  Republishing them is a hardware-verification claim, made one runner at a time,
  and has not been done (#582). `release.yml` checks that this list is exactly
  what `hack/checkpins` reports at the tag.
  - `clockprobe`: pinned `v0.7.1`, built from `b0f4da2ecdad`
  - `clockprobe-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `compute-smoke`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `compute-smoke-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `dcgm-diag`: pinned `v0.7.3`, built from `27bba5c0be19`
  - `disk-io`: pinned `v0.1.2`, built from `7fac78544692`
  - `gemm-sweep`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `gpu-burn`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `gpu-burn-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `gpudirect-rdma`: pinned `v0.6.4`, built from `28ab7849f933`
  - `host-health`: pinned `v0.7.2`, built from `a226248777df`
  - `ib-write-bw`: pinned `v0.6.5`, built from `605e996e11b5`
  - `memory-bw`: pinned `v0.8.0`, built from `b0f4da2ecdad`
  - `memory-bw-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `memory-stress`: pinned `v0.6.2`, built from `1364198fb379`
  - `nccl`: pinned `v0.9.1`, built from `10e3c40a9509`
  - `tcp-baseline`: pinned `v0.1.2`, built from `8c4ab0c33b78`
  - `thermal-soak`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `thermal-soak-rocm`: pinned `v0.1.0`, built from `368e98649b37`

## [0.11.1] - 2026-12-17

A patch release that completes v0.11.0. v0.11.0's release run published the
operator image and the chart, then stopped before the `burnin` CLI, so v0.11.0
has no CLI archives and no GitHub release. v0.11.1 publishes all three from one
tag. It changes no default runner pin.

### Fixed

- v0.11.0's CLI assets weren't published because release-cli's test step hit
  go test's default timeout: `./runners` runs longer than the default 10
  minutes per package. The step now passes `-timeout 30m`, as CI does, and a
  test in `hack/releaseworkflow` fails any workflow step that runs `go test`
  over `./...` or `./runners` without a `-timeout`.

### Known issues

- Published with `acknowledge_stale_pins`: these 19 default runner pins were
  built from a commit older than their runner's current source, so a node that
  uses the default image does not run the source this release describes.
  Republishing them is a hardware-verification claim, made one runner at a time,
  and has not been done (#582). `release.yml` checks that this list is exactly
  what `hack/checkpins` reports at the tag.
  - `clockprobe`: pinned `v0.7.1`, built from `b0f4da2ecdad`
  - `clockprobe-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `compute-smoke`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `compute-smoke-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `dcgm-diag`: pinned `v0.7.3`, built from `27bba5c0be19`
  - `disk-io`: pinned `v0.1.2`, built from `7fac78544692`
  - `gemm-sweep`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `gpu-burn`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `gpu-burn-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `gpudirect-rdma`: pinned `v0.6.4`, built from `28ab7849f933`
  - `host-health`: pinned `v0.7.2`, built from `a226248777df`
  - `ib-write-bw`: pinned `v0.6.5`, built from `605e996e11b5`
  - `memory-bw`: pinned `v0.8.0`, built from `b0f4da2ecdad`
  - `memory-bw-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `memory-stress`: pinned `v0.6.2`, built from `1364198fb379`
  - `nccl`: pinned `v0.9.1`, built from `10e3c40a9509`
  - `tcp-baseline`: pinned `v0.1.2`, built from `8c4ab0c33b78`
  - `thermal-soak`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `thermal-soak-rocm`: pinned `v0.1.0`, built from `368e98649b37`

## [0.11.0] - 2026-12-13

The first release from `main` since v0.10.4. v0.10.5 and v0.10.6 were
CLI-only patch releases cut on `release/v0.10`.

**Read before upgrading: breaking and behaviour changes.**

- **Generated memory-stress profiles fail closed without ECC** (#1148).
  `burnin profile generate` now gives the host-memory test the DIMM ECC gate
  (`dimmUncorrectedDelta`). On a host with no readable ECC/EDAC the gate cannot
  be measured, so that test is an Error, not a Pass. Pass `--no-host-ecc` to
  drop the gate explicitly; the profile is then annotated to say that DIMM ECC
  was not judged.
- **`burnin run --detach` runs as a systemd unit** (#1155). Where systemd is
  PID 1, a detached run starts through `systemd-run` as the transient unit
  `burnin-<run-uid>.service`, so it survives logout. A non-root run goes in the
  user manager and warns when lingering is off (`loginctl enable-linger`). The
  new `burnin status DIR` reports a session as running or dead, and
  `burnin resume` refuses a live session.
- **Sink envelopes carry an optional per-run `sequence`** (#1161). The
  operator assigns it when a delivery becomes owed and keeps it across retries
  and restarts. Delivery is unordered as well as at-least-once: receivers that
  need order should sort a run's envelopes by `sequence`. The field is optional
  and `schemaVersion` stays `v1`. The `burnin` CLI does not send it.
- **The `burnin` CLI no longer starts runner containers with `--rm`** (#1147),
  so it can read why a container died. It removes them itself on every exit
  path, and a startup sweep removes up to 32 exited containers that carry the
  run label and whose session is not live.
- **Kubernetes 1.37 libraries** (#1168, #1173). The operator is built against
  `k8s.io/*` v0.37.4 and `controller-runtime` v0.25.3, and CI now tests on a
  Kubernetes 1.37.0 envtest control plane and a `kindest/node:v1.37.0` kind
  cluster. The CRDs were regenerated (field descriptions only). See
  [docs/compatibility.md](docs/compatibility.md).
- disk-io and disk-soak refuse a RAM-backed or non-block target (tmpfs, ramfs,
  overlay, zram) instead of measuring it (#1110).
- A test whose memory limit cannot hold its `sharedMemorySize` plus runner
  headroom is refused when the run is planned (#1122).
- A soak's measurands taken after a snapshot that ended in Error move to the
  non-gating `partialMetrics` (#1131).
- `device_fold` omits a key that any device failed to read, so a gate on it
  fails closed rather than judging the devices that did read (#1125).
- `node-telemetry.jsonl` is format version 2: `unreadable` now means a failed
  read only, and sources absent by design go in a new `absent` map and the
  evidence-only `nodeTelemetryAbsent` metric (#1133).

Runner images: this release changes no default runner pin, and 19 of the
default pins are older than their runner's source. v0.11.0 is published with
`acknowledge_stale_pins`; the 19 are listed under Known issues below. Runner
source that changed in this release reaches a default image only after that
runner is republished and verified on hardware. **Hardware verification of the
current runner source is pending.** Until it is done, that source ships only
as the `v0.11.2-unverified` images listed under Known issues, which a site can
opt into with `spec.runner.image`; no default points at one.

**If this is your first look at the project, start here.** This repository has
been public since around v0.3.0, and earlier notes were written for people who
were already following along. This paragraph and the list below are the
introduction those notes never gave.

Glimmer Burn-In is a Kubernetes operator, a `burnin` CLI and a set of runner
images for hardware acceptance testing of GPU and accelerator nodes. You
describe a burn-in profile once and run it against a node, a pair of nodes or a
group of nodes. Each run gives a pass/fail verdict that you can gate
provisioning on. The verdict fails closed: if a test could not run or could not
measure, the result is `Error` (hardware not judged), never `Pass`. The operator
imports no control plane. It reports verdicts through a `BurnInSink` (webhook,
ConfigMap or Prometheus). The same verdict code runs on bare metal through
`burnin run`. Start with [docs/quickstart.md](docs/quickstart.md).

What is verified and what is not:

- **Hardware.** A default runner image is a hardware-verification claim. Each
  pin in `pkg/runnerimages/images.go` records what it was run on, and that is
  almost entirely one two-node NVIDIA GB10 (DGX Spark) fleet. The `-rocm`
  images target gfx1151. Nothing has been verified on other GPU models,
  datacenter fabrics or larger fleets.
  [docs/compatibility.md](docs/compatibility.md) lists exactly what was run.
- **`-unverified` image tags are not hardware claims.** They are published so
  that a site can opt in by naming one. Nobody has run them on hardware, and no
  default points at one. They are signed and attested like every other image,
  because the tag describes hardware testing, not provenance.
- **Provenance.** Operator and runner images are signed with cosign keyless,
  and so is the chart from the first release after chart signing landed. Each
  signature is bound to this repository's publish workflow at `main` or a
  `v*` tag. Images published before signing landed carry no signature.
  CI checks one published image on every change, from outside and by digest,
  with [hack/signing/verify-published-image.sh](hack/signing/verify-published-image.sh)
  (see [docs/verifying-images.md](docs/verifying-images.md)). GitHub SLSA
  attestations started with the publishes after #935. Operator images up to
  `v0.10.4` are signed but have no GitHub attestation.
- **The API is `v1alpha1`.** It can still change between minor versions;
  [docs/upgrading.md](docs/upgrading.md) covers each change.
- **The Go module path will move** to `burnin.glimmer.ai/burnin` once that
  domain serves the `go-import` tag (#1079). Until then, import
  `github.com/baldwinSPC/glimmer-burnin`.

### Added

- The node agent serves each NVMe controller's SMART log
  (`GET /v1/nvme/smart`), and host-health reads it through the agent's
  socket when the socket is mounted, so it needs no `CAP_SYS_ADMIN` or
  privileged pod for the NVMe keys (#647). As with the kernel log, an agent
  that cannot serve the log makes the run an Error, never a fallback. The
  shipped DaemonSet and chart mount the host's `/dev` read-only for it, and
  the systemd unit adds `CAP_SYS_ADMIN` to its bounding set.
- `hack/signing/verify-published-image.sh` and a `verify-published-image` CI
  job: verify a published image's signature and provenance attestation from
  outside, with no registry credentials and with the keyless identity pinned to
  this repository's publish workflow. CI runs it against one image pinned by
  digest (#179).

- A configurable label domain (#601, #643): `--label-domain` on the operator,
  `labelDomain` in the chart and `BURNIN_LABEL_DOMAIN` for the CLI set the
  domain of every label, annotation and taint key: `burnin.<domain>/...` for
  the operator's own, `<domain>/gpu-arch` and `<domain>/hw-class` for the
  platform node labels it reads. The default, `glimmer.ai`, keeps every key
  byte-identical. The API group stays `burnin.glimmer.ai`. Changing the domain
  of a running install needs the migration in `docs/label-domain.md`.
- Node-telemetry windows from the node agent (#647): `burnin agent` now runs
  the `pkg/nodetelemetry` sampler and serves per-test windows of it (series
  and `node*` aggregates) on its socket. A profile's new `spec.nodeAgent` adds
  a `burnin agent window` native sidecar to every runner pod, and the operator
  merges the window's `node*` metrics before the verdict, so `node*` gates work
  in a cluster. With no agent, or one that is unreachable, no `node*` metric is
  merged and such a gate still fails closed.
- A verified `publish-runner.yml` run now opens (or updates) one pull request
  that pins the default runner images it published to their new digests,
  through `hack/runnerpins` (fixture-tested, with `-dry-run`). Unverified
  publishes never touch the defaults (#1014).
- A hard-locked node as run evidence (#647): the node agent keeps a record of
  the boots that ended without its clean stop (a crash, a power cut or a hard
  lock) and carries it across reboots. The window sidecar passes the run's
  start, and each window then reports `nodeUncleanStops`, the unclean stops
  since the run began, so an `Equal 0` gate fails every test after a node came
  back from a lock-up. When the record cannot cover the whole run (no boot
  id, or an agent or state file newer than the run) the metric is omitted and
  the gate fails closed.
- host-health reads the kernel log through the node agent (#647): with the
  agent's socket mounted (`BURNIN_NODE_AGENT_SOCKET`, default
  `/run/glimmer-burnin/agent.sock`), it asks the agent's new `GET /v1/kmsg`
  for its two reads instead of opening `/dev/kmsg`, so its pod needs no
  `privileged: true` or `runAsUser: 0` for Xid, MCE, EDAC and AER records.
  `xidSource` is `agent`. An agent that is unreachable or answers with an
  error, an overrun or a gap leaves the node unjudged (Error), with no
  fallback to another source. With no socket, nothing changes.

- Node telemetry (#949): `pkg/nodetelemetry` is one sampler with one
  versioned field set, covering CPU package temperature, throttle counts,
  frequency and RAPL power, EDAC ce/ue, NVMe composite temperature and alarm,
  NIC hwmon, thermal zones and amdgpu hwmon. `burnin run` files each test's
  window as `raw/<test>/node-telemetry.jsonl`
  (`--node-telemetry-interval`, default 1s), and the window's `node*`
  aggregates join the test's metrics before the verdict. An unreadable field
  is omitted and counted, never zeroed. See `docs/node-telemetry.md`.
- `spec.preflight`: opt-in checks before a run takes its targets (node exists,
  Ready, hostname label, not held, devices allocatable, fabric prerequisites of
  Pair/Group tests, device count against the NodeFingerprint, runner images
  resolve). Each check that ran is its own `Preflight<Check>` condition.
- `spec.target.drain` (`mode`, `timeoutSeconds`, `ignoreDaemonSets`,
  `podSelector`) and `spec.onFailure` (`action`, `taint`, `label`).
- `burnin release <node>`.
- `BurnInSchedule.spec.runTemplate` carries `preflight` and `onFailure` onto the
  runs it creates.
- RBAC: `pods/eviction` `create`.
- CHANGELOG.md, docs/compatibility.md and docs/upgrading.md, with tests that
  keep them current (#688).
- `hack/changeloggen`, which drafts this section from merged pull requests and
  their labels (#688).
- **Operator:** before a disk-io or disk-soak runner writes to a hostPath, a
  `burnin hostpath-probe` init container, run from the operator's own image
  (`--hostpath-probe-image`), checks the directory is writable as the runner's
  uid (#1137).
- **Operator and CLI:** NCCL, RCCL and hpl-mxp runners get a sized `/dev/shm`
  (8 GiB by default; `spec.runner.sharedMemorySize`) on both dispatchers
  (#1112).
- **CLI:** `burnin status DIR` (#1155).
- **CLI:** `burnin run` checks that the scratch directory is writable before
  launch and on `--dry-run` (#1134).
- **Runners:** pulse mode reports `pulsePowerStepW`, and the samples gate it at
  50 W or more. power-swing-rocm declares it `n/a`, so on AMD that gate fails as
  unmeasurable; the samples say to drop it on such parts (#1149).
- **Runners:** clockprobe prints `fmaThroughputSpreadPct` (#1114).
- **Runners:** host-harness conformance runs every C++ runner's entry logic
  through every conformance fault, and CI fails a runner that is not
  registered (#629, #771); every CUDA and ROCm image is run with no GPU in CI
  and must fail closed (#629).
- **Runners:** RTX PRO 6000 Blackwell first-contact captures, as docs and test
  data. The proposed catalog patch is not applied (#1111).
- **Sinks and API:** the optional envelope `sequence` (#1161).
- **Supply chain:** CI verifies one published runner image from outside, by
  digest, with no registry credentials (#179). The five `-rocm` runner defaults
  are pinned by digest at their existing tags (#531).

### Changed

- With `spec.nodeAgent` set, a host-health runner (and a fault watcher) is
  given the agent's socket by the operator: `socketDir` read-only,
  `socketGroup` as a supplemental group, and `BURNIN_NODE_AGENT_SOCKET`. A
  `Socket`-typed hostPath holds the pod until the agent's socket exists, so
  on a node without the agent the attempt is an Error rather than a run
  without it (#647). Profiles without `spec.nodeAgent` are unchanged.
- **`burnin run`: a soak that skips after it has measured is `Failed`**
  (#1058). When a segment exits `2` after earlier segments measured the
  devices, `burnin run` now settles the test `Failed` with a message starting
  `DevicesLostDuringSoak` and the aggregate as its evidence, as the operator
  already did; it used to settle it `Skipped`, which could exit `2` ("not
  judged") for a partly measured node. The rule now lives in `pkg/engine`, so
  both dispatchers apply it. A skip on the first segment is still `Skipped`.
- **Go API (deprecation):** each label, annotation and taint key in
  `api/v1alpha1`, `api/v1beta1` and `pkg/localrun` now has a function that
  follows the label domain (`AnnotationCordonOwnerKey()`, `FailureTaintKey()`,
  `LabelRunKey()`, ...). The old constants stay, with their default-domain
  values, and are deprecated: they are correct only for the default domain.

- **A node with a device-holding pod on it is refused by default.**
  `spec.target.drain` defaults to `mode: Refuse`: a target with a pod holding
  an extended resource (a device) on it refuses the run at pre-flight, before
  anything is cordoned (`Admitted=False`, reason `PreflightFailed`). Set
  `drain.mode: Evict` to evict such pods through the Eviction API, honouring
  PodDisruptionBudgets, or `drain.mode: None` for the previous behaviour.
- **A node that FAILED stays out of service by default.** `spec.onFailure`
  defaults to `action: KeepCordoned`: the nodes a Failed run's results name stay
  cordoned with a `burnin.glimmer.ai/failure-hold` annotation until released
  with `burnin release <node>` (or the `burnin.glimmer.ai/release-hold`
  annotation). Set `onFailure.action: Release` for the previous behaviour.
  Passed, Error and Cancelled runs release as before.
- CI pins the e2e kind node image to `kindest/node:v1.34.0` by digest, so the
  Kubernetes version it runs on is recorded in `ci.yml` (#688).
- clockprobe: an unreadable rated memory clock is now a runner `Error`, not an
  omitted metric. `NOT_SUPPORTED` from NVML reads as `n/a`. `memClockPct` is
  gateable (Acceptance), is folded Min across devices, and is now also
  reported by clockprobe-rocm from `pp_dpm_mclk`. No default threshold ships
  (#301, #997). **Not yet confirmed on hardware:** GB10's NVML is expected
  to answer `NOT_SUPPORTED` for the max memory clock. If it answers anything
  else, every GB10 becomes an `Error`. Check on a Spark before the clockprobe
  image is republished as verified.
- **Operator:** the failure hold records every run whose hold was released
  (up to 16), so a later pass of the same run does not hold the node again
  (#1145, #1152).
- **CLI:** detached runs use `systemd-run` (#1155); runner containers start
  without `--rm` (#1147); the checkpoint sequence is unique and strictly
  increasing, and is kept in `journal.json` so a resume continues above it
  (#1163).
- **CLI:** a runner killed by a signal is an Error that names what killed it,
  and reads `OOMKilled` on exit 137 (#1147).
- **CLI:** under bare-metal `burnin run`, request-free GPU tests and host-health
  get the NVIDIA devices, a GPU limit below the board isolates that many
  devices (NVIDIA and AMD), and fingerprint-probe no longer counts an
  integrated GPU beside discrete ones (#1087, #1088, #1107, #1108, #1115,
  #1119).
- **CLI:** `burnin sanitize` accepts real multi-GPU results, keeps dotted
  node-telemetry field names and drops `gpuUuidDigests` (#1107, #1117, #1118).
- **Runners:** rvs-diag is held to the ROCm line by name (#992). Node telemetry
  ignores an integrated GPU beside NVIDIA ones (#1133).
- **Sinks and API:** `docs/sinks.md` says delivery is unordered and how to
  order by `sequence` (#1161).
- **Supply chain:** Kubernetes libraries v0.37.4, `controller-runtime`
  v0.25.3, logr v1.4.4, client_golang v1.25.0, `actions/upload-artifact`
  v7.0.2 and `actions/download-artifact` v8.0.2, all SHA-pinned (#1168).
  Dependabot ignores non-LTS Ubuntu tags (#1166).
- **Supply chain:** CI tests on Kubernetes 1.37.0 (envtest) and kind v0.33.0
  with `kindest/node:v1.37.0` (#1173).
- **Docs:** every page under `docs/` and the README reviewed against `main`,
  and a MkDocs site built strictly on every PR and deployed to GitHub Pages
  (#947).

### Fixed

- The tag-driven release fails closed on every artifact (#687). `release.yml`
  refuses to start if the tag no longer names the commit the run builds, and
  ends with a read-only check that the operator image exists, is signed and was
  built from the tag's commit, that the chart exists and is signed, and that
  the GitHub release is published with every CLI archive, signature,
  certificate, SBOM and the signed checksums. `release-cli.yml` refuses to add
  assets to a release that already exists. `hack/checkpins` now also requires
  every pinned runner tag to exist and still name its pinned digest, and exits
  2 (not 1) when a pin cannot be checked, so `acknowledge_stale_pins` can no
  longer wave a missing image through as a stale one.
- **Operator:** a released failure hold stays released (#1145).
- **Runners:** a memory-bw-rocm use-after-free, and fail-open paths found by
  the host-harness conformance matrix (#629, #771).
- **Runners:** mixed-device ECC reads `n/a` correctly (#1131).
- Test-only deflakes: disk-soak deadline counts, host-harness O_DIRECT and AER
  fault-window rows, the slow-sink outbox test and the delivery-sequence test
  (#1085, #1141, #1143, #1159, #1171).

### Known issues

- Published with `acknowledge_stale_pins`: these 19 default runner pins were
  built from a commit older than their runner's current source, so a node that
  uses the default image does not run the source this release describes.
  Republishing them is a hardware-verification claim, made one runner at a time,
  and has not been done (#582). `release.yml` checks that this list is exactly
  what `hack/checkpins` reports at the tag.
  - `clockprobe`: pinned `v0.7.1`, built from `b0f4da2ecdad`
  - `clockprobe-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `compute-smoke`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `compute-smoke-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `dcgm-diag`: pinned `v0.7.3`, built from `27bba5c0be19`
  - `disk-io`: pinned `v0.1.2`, built from `7fac78544692`
  - `gemm-sweep`: pinned `v0.7.0`, built from `6d1e0dc5bdcd`
  - `gpu-burn`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `gpu-burn-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `gpudirect-rdma`: pinned `v0.6.4`, built from `28ab7849f933`
  - `host-health`: pinned `v0.7.2`, built from `a226248777df`
  - `ib-write-bw`: pinned `v0.6.5`, built from `605e996e11b5`
  - `memory-bw`: pinned `v0.8.0`, built from `b0f4da2ecdad`
  - `memory-bw-rocm`: pinned `v0.1.0`, built from `368e98649b37`
  - `memory-stress`: pinned `v0.6.2`, built from `1364198fb379`
  - `nccl`: pinned `v0.9.1`, built from `10e3c40a9509`
  - `tcp-baseline`: pinned `v0.1.2`, built from `8c4ab0c33b78`
  - `thermal-soak`: pinned `v0.7.2`, built from `d20119b6b30d`
  - `thermal-soak-rocm`: pinned `v0.1.0`, built from `368e98649b37`
- Hardware verification pending: the current source of these runners, built
  from `49c06da2`, is published as `v0.11.2-unverified` images. Nobody has run
  these on hardware yet, and no default points at one. A site that wants a
  runner's current source before it is verified can name one in
  `spec.runner.image`, by digest:
  - `ghcr.io/baldwinspc/glimmer-burnin-clockprobe:v0.11.2-unverified@sha256:041624f9b4a36707d062a6c35f3b8dcad977f21af9a0d4fcab82eefe0515d86a`
  - `ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.11.2-unverified@sha256:0318c1f906c94d083fa0c10dcc53e1fb11880301b870ad249e15fdef0e28ea21`
  - `ghcr.io/baldwinspc/glimmer-burnin-dcgm-diag:v0.11.2-unverified@sha256:6de958d39f6fea0554816169c141888163b1323b08a6c0dfb3d823bcfe02c1a2`
  - `ghcr.io/baldwinspc/glimmer-burnin-gemm-sweep:v0.11.2-unverified@sha256:023a0955835cff7e178960dd1e4341c0f94e0bb4fe306bc254ae818d030689cb`
  - `ghcr.io/baldwinspc/glimmer-burnin-gpu-burn:v0.11.2-unverified@sha256:f93383bebcd3ddea9cb48fb0eb263b53c52dc7c7bd213b30d204aa531f5c984f`
  - `ghcr.io/baldwinspc/glimmer-burnin-gpudirect-rdma:v0.11.2-unverified@sha256:db9cac11ea43525d84421d4a20fa6b5a7cf3d878c3932071459289ab57de8e2b`
  - `ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.11.2-unverified@sha256:a779d1cf4808a3a248cb9bb77eab2fe56dc1f3b674c124d984378fe24ff8fc27`
  - `ghcr.io/baldwinspc/glimmer-burnin-ib-write-bw:v0.11.2-unverified@sha256:98d829e5e32a8b5740d751c163daa11eb8d79bc9a677b1b3b64e14f302ae6050`
  - `ghcr.io/baldwinspc/glimmer-burnin-memory-bw:v0.11.2-unverified@sha256:98a8ddb99be4c81f78bfbf4cb3631b883c6eefecce9a00e3277cc371920bb307`
  - `ghcr.io/baldwinspc/glimmer-burnin-memory-stress:v0.11.2-unverified@sha256:ba29ef7a22032d11f8fe8f369762b4dc2e91fd3e7994eb421a9665c3bf2c34e7`
  - `ghcr.io/baldwinspc/glimmer-burnin-nccl:v0.11.2-unverified@sha256:27d00a68cedfedf96a570662a872600483cba956bacdc50df665c9cf765f8b92`
  - `ghcr.io/baldwinspc/glimmer-burnin-thermal-soak:v0.11.2-unverified@sha256:0341994adae7556ada5a30fc2bc3ed7e81588a06c898d559c20973183c26b3f8`
  - `ghcr.io/baldwinspc/glimmer-burnin-clockprobe-rocm:v0.11.2-unverified@sha256:8ab69d4cb6715605ff3126e61206dc9ba66a5db34d095c92e4729e2db886558b`
  - `ghcr.io/baldwinspc/glimmer-burnin-compute-smoke-rocm:v0.11.2-unverified@sha256:06222d6037550fbfacb7c96833f7fb08f90413a07ac0c0e6eb4db27f7a69b4a6`
  - `ghcr.io/baldwinspc/glimmer-burnin-gpu-burn-rocm:v0.11.2-unverified@sha256:c45c8e96a4a18a8099e4fa2e3815aece870f5b13f50a420976ffafdb57ffe5e8`
  - `ghcr.io/baldwinspc/glimmer-burnin-memory-bw-rocm:v0.11.2-unverified@sha256:aa9e984a2948be90caaf616ead8831e0280cced55bfe7fb5b44591284597dbc4`
  - `ghcr.io/baldwinspc/glimmer-burnin-thermal-soak-rocm:v0.11.2-unverified@sha256:b8c7a9b908a0f9a4e77fc0d310ee684f7baa1193abc97d0d07015d68f5509bf4`
  - `ghcr.io/baldwinspc/glimmer-burnin-disk-io:v0.11.2-unverified@sha256:19b8d621a1e040e83dde44d8084f91418d4a8e912e8a98d56ddba56ca1f82c24`
  - `ghcr.io/baldwinspc/glimmer-burnin-tcp-baseline:v0.11.2-unverified@sha256:9ea650a22d787581cc3565804d09adc306cded7d9db5bf8c01bafbf9aaed7c71`
  - `ghcr.io/baldwinspc/glimmer-burnin-power-swing:v0.11.2-unverified@sha256:41366637cf22a4d891b00e6ebdc4592a42e9dbbdc1d619699b59f0345af41ffd`

## [0.10.6] - 2026-12-12

Cut on `release/v0.10` from v0.10.5. Main carries the same fix as #987.

### Changed

- Pin the operator manifest, chart and verification examples at v0.10.6 (#990).

### Fixed

- localrun: name each container path once, so youki no longer fails container
  create when a device path (host-health's `/dev/kmsg`) arrives both as a
  device and as a bind mount (#986, #988).

### Known issues

- No operator image was published for this tag: only `release-cli` ran, and
  `ghcr.io/baldwinspc/glimmer-burnin:v0.10.6`, which the chart and manifest
  pin, did not exist when this entry was written.

## [0.10.5] - 2026-12-12

Cut on `release/v0.10` from v0.10.4, for the `burnin` CLI.

### Changed

- Build on go1.26.12 and golang.org/x/net v0.64.0 (#788, #982).
- Pin the operator manifest, chart and verification examples at v0.10.5 (#984).

### Fixed

- localrun: keep a container launch error and the runner's stderr, so a failed
  OCI create is an Error with the runtime's message instead of a Failed
  hardware verdict (#607, #608, #982).

### Security

- go1.26.12 and golang.org/x/net v0.64.0 fix GO-2026-7037, GO-2026-7039,
  GO-2026-7049, GO-2026-7051 and GO-2026-7052, which govulncheck reported as
  reachable on v0.10.4 plus #608 (#982).

### Known issues

- No operator image was published for this tag: only `release-cli` ran, and
  `ghcr.io/baldwinspc/glimmer-burnin:v0.10.5`, which the chart and manifest
  pin, did not exist when this entry was written.

## [0.10.4] - 2026-11-27

### Changed

- Build on go1.26.11 (GO-2026-6859) (#604).
- Pin the operator manifest, chart and verification examples at v0.10.4 (#605).

### Fixed

- envelope: send `baseline` when it is false (#602, #603).

### Known issues

- Published with `acknowledge_stale_pins`: seven runner pins are older than
  their runners' source. No runner changed since v0.10.3. See v0.10.0 for the
  list; republishing them is tracked in #582.

## [0.10.3] - 2026-11-03

### Changed

- Pin the operator manifest, chart and verification examples at v0.10.3 (#596).

### Fixed

- Run podman directly behind podman-docker's shim, and report the runtime's
  error (#595).

### Known issues

- Published with `acknowledge_stale_pins`, with the same seven stale runner
  pins as v0.10.0 (#582).

## [0.10.2] - 2026-11-01

### Security

- Bump golang.org/x/net to v0.62.0 (#593). This supersedes v0.10.1, whose
  post-publish scan found golang.org/x/net v0.60.0 with GO-2026-6866 and
  GO-2026-6860.

### Known issues

- Published with `acknowledge_stale_pins`, with the same seven stale runner
  pins as v0.10.0 (#582).

## [0.10.1] - 2026-11-01

Superseded by v0.10.2. Do not deploy the v0.10.1 operator image.

### Changed

- Bump the toolchain to go1.26.10 (#586).
- Pin the operator manifest, chart and verification examples at v0.10.1 (#591).
- localrun: export `StopTimeout`, the bound a caller's kill grace must exceed
  (#592).

### Fixed

- localrun: stop the containers a run started when its context ends (#584,
  #585).
- e2e: load the runner image saved for one platform (#587).

### Known issues

- The operator image carries golang.org/x/net v0.60.0 with GO-2026-6866 and
  GO-2026-6860 (html.Render, html.Parse; fixed in v0.62.0). Fixed by v0.10.2.
- Published with `acknowledge_stale_pins`, with the same seven stale runner
  pins as v0.10.0 (#582).

## [0.10.0] - 2026-10-16

### Added

- Seal bare-metal results, add producer provenance, add `burnin verify` (#537,
  #553).
- `burnin baseline` and `compare`: turn replicate runs into a distribution
  (#536, #555).
- `burnin sanitize`: a copy of a result that can leave the site (#548, #554).
- `compare`: flag two nodes that share a drive (#540, #565).
- api: `RunnerSpec.supplementalGroups`, the least-privilege `/dev/kfd` grant
  (#535, #566).
- envelope: carry the planned-execution count and the nodes under test (#573,
  #578).
- cpu-bench: a host CPU FMA and STREAM kind (#542, #560).
- disk-io: 4 KiB random-read IOPS and p99 latency (#545, #558).
- memory-bw: measure managed (unified) memory bandwidth (#543, #559).
- fingerprint-probe: report CPU, memory and NVMe identity from sysfs (#541,
  #552).
- gemm-sweep: report the clock, temperature, power and throttle state it
  measured under (#544, #561).
- clockprobe and fabric-soak: emit the drift signal (#547, #562).
- soak family: emit the telemetry series and a clock-drift signal (#546, #557).
- host-health: a gateable `kernelFatalErrors` that ignores corrected records
  (#538, #550).
- localrun: honour `runAsUser` and capabilities, and refuse them as the
  operator does (#567, #568).

### Changed

- `-rocm` runners: rebase on ROCm 7.2.3, refuse a missing code object before
  launch, and fix clockprobe's idle load (#531, #564, #569).
- Bump the toolchain to go1.26.9 and golang.org/x/net to v0.60.0 (#579, #580).
- publish-operator: block a release on stale runner pins, out loud (#509,
  #512).
- dcgm-diag: memory's GB10 skip is a DCGM-version fact, not an architectural
  one (#435, #516).
- nccl: rank 0 no longer needs `BURNIN_ROOT_HOST` (#517, #519).
- tcp-baseline: the server discovers its own path from the client's handshake,
  not `TCP_BASELINE_INTERFACE` (#482, #514).
- Pin the operator manifest, chart and verification examples at v0.10.0 (#581).
- Runner pins moved by this release's pin commits: clockprobe v0.7.1 (#521),
  dcgm-diag v0.7.3 (#524), host-health v0.7.2 (#523), ib-write-bw v0.6.5
  (#529), memory-bw v0.8.0 (#522), nccl v0.9.1 (#520), tcp-baseline v0.1.2
  (#526), thermal-soak and gpu-burn v0.7.2 (#525).

### Fixed

- nccl: a stray metric stops leaking (#518, #519).
- host-health: stop counting boot-time AER enablement as hardware errors
  (#551, #556).
- tcp-baseline: record the real two-Spark Pair verification for #482 (#515).

### Known issues

- Published with `acknowledge_stale_pins`. These seven runner pins are older
  than their runners' source, so the source changes above are not in the pinned
  images: thermal-soak v0.7.2 and gpu-burn v0.7.2 (soak-family telemetry series
  and clock-drift signal), memory-bw v0.8.0 (managed memory bandwidth), disk-io
  v0.1.2, clockprobe v0.7.1 (drift signal and idle-load fix), host-health
  v0.7.2 (`kernelFatalErrors` and boot-time AER changes), gemm-sweep v0.7.0
  (clock, temperature, power and throttle report). Republishing is tracked in
  #582. The operator-side changes (supplementalGroups, the envelope's progress
  fields, sealed results and provenance) are in the operator image.

## [0.9.0] - 2026-08-27

The fabric-runner correctness release.

### Changed

- Pin nccl to v0.9.0, the first image containing the multi-rail selector (#507,
  #510).
- Pin the operator at v0.9.0 (#511).

### Fixed

- fabric-soak: a refused control connection is not a link failure (#496, #508).
- nccl: pin every rail of a multi-rail collective, not just one (#489, #501).
- nccl: declare the sweep the floor was derived from (#502, #506).

## [0.8.0] - 2026-08-26

### Added

- `RunnerSpec.Capabilities` (#452).
- `RunnerSpec.prepare`, the initContainer route the docs already promised (#375,
  #476).
- envelope: `Applied`, the denominator `violations` and `notEvaluated` cannot
  give (#262, #473).
- memory-retention: a memtest86+-shaped bit-fade TestKind (#425, #472).
- power-swing: a power-delivery transient probe TestKind (#166, #470).
- tcp-baseline v0.1.0 published and pinned (#237, #457); republished as v0.1.1
  (#458).
- disk-io v0.1.1 published and pinned (#242, #458); republished as v0.1.2 because
  v0.1.1 was built before its own PR merged (#460).
- clockprobe: `ratedMemClockMHz` and `memClockPct` as Evidence (#301, #463).
- memory-bw and memory-bw-rocm: multi-device conversion (#431, #469).
- xpu-diag: Intel XPU Manager spike, unverified scaffolding, publishing deferred
  (#172, #477).
- fabric-soak: a debug knob to make the server hang deliberately (#498, #500).
- publish-runner.yml: derive each runner's platform matrix instead of building
  every runner for amd64 and arm64 (#319, #466).
- hack/checkpins: catch a pinned runner image that has drifted from its own
  source (#379, #446).

### Changed

- Runner pins: clockprobe, compute-smoke, gpu-burn, thermal-soak and gemm-sweep
  at v0.7.0 (#437); dcgm-diag, host-health and memory-bw at v0.7.1 (#448);
  thermal-soak and gpu-burn at v0.7.1 for the Xid-watch fix (#443); dcgm-diag and
  nccl to freshly republished images (#447, #453).
- Operator cut as v0.7.1 (#439), v0.7.2 (#444) and bumped to v0.7.3 (#454), then
  pinned at v0.8.0, everything since v0.7.0 (#505).
- node-acceptance: lower `sustainedClockPct`'s floor to 65 (#455, #467).
- nccl: raise the collective floor to reject a single-rail measurement (#489,
  #493).
- dependency bump: the kubernetes group, 3 updates (#475).
- fabric-soak: the server learns its peer from an accepted connection, not DNS
  (#484, #495); the server gets a grace period past its own deadline (#459,
  #465); the server's log names restarts as windows (#480, #481).
- pair: capture a condemned server's log before it is destroyed (#490, #492),
  keeping head and tail, not tail alone (#497).

### Fixed

- The operator now refuses a profile that sets the contract's own env (#404,
  #445).
- Threshold linter: the n/a-on-single-device advice generalizes (#405, #450).
- Group e2e: the rendezvous no longer trusts `connect()` as "joined" (#414,
  #451).
- Thread the Xid watch into what the soak family actually prints (#441, #442).
- Mark the terminal envelope owed before, not after, the calls that can fail
  (#461, #464).
- Excused-NotRun now also names outright-skipped subtests (#371, #449).
- dcgm-diag: refuse a gated plugin with no explicit long-enough duration (#370,
  #468).
- host-health: fix a documented kmsg recipe that does not actually work (#302,
  #471); widen the retention test's heap margin from a fifth to a third (#488,
  #491).
- nccl: stop blaming memlock for a value already confirmed sufficient (#478,
  #487).
- tcp-baseline: `ifaceForAddr` says why it could not resolve a route (#482,
  #486).
- `config/samples/fabric-soak.yaml`: add the `privileged: true` the sample was
  missing (#480, #485).
- node-acceptance.yaml: explain why dcgm-diagnostics errors on GB10 out of the
  box (#440).
- Add the two remaining Group-scope record-before-kill tests (#372, #462).
- runners/ib-write-bw: extend the fabric drift guard to cover fabric-soak (#494,
  #499).

## [0.7.0] - 2026-08-22

The multi-device conversion and everything since v0.6.4.

### Added

- Multi-device: a Node verdict describes every accelerator. Step 1 is the
  design, the contract, the operator's two halves and the shared fold header
  (#420). clockprobe (#427), compute-smoke (#428), gemm-sweep (#429), and
  thermal-soak and gpu-burn (#421) iterate every allocated device (NVIDIA and
  ROCm where applicable) (#400).
- Group scope on bare metal, and a collective nobody finished has no verdict
  (#413).
- The bare-metal dispatcher expands variants, through the operator's own code
  (#409).
- nccl: intra-node all-reduce and three more collectives, over
  `ncclCommInitAll`, at Node scope (#407).
- Group: combine a metric across ranks by what the metric says it is (#383).
- A profile library at six duration classes, and the guard that keeps a copied
  one from failing silently (#426).
- Habana/Gaudi as a named vendor, and the GB10 VGA-class fingerprint gap fixed
  (#424).
- Declare on the node that a burn-in's heat is deliberate (#378).
- A soak now says whether the driver logged a fault during its own load window
  (#417), and a soak killed at minute 200 now says what it measured (#412).
- gemm-sweep gets a default image, so its own sample can be applied (#387).

### Changed

- Samples request the node's board; document that bare metal already did (#401,
  #432).
- A lingering Pair server is condemned, not deleted on the spot (#396).
- Documentation stops naming the private control plane it exports verdicts to
  (#411).
- Pin the operator at v0.7.0: the multi-device conversion and everything since
  v0.6.4 (#436).
- The Pair fabric sample sets the two fields it cannot work without (#384).
- pair-network-acceptance.yaml: drop the nccl test's unnecessary
  `rdma/rdma_shared_device_a` resource request (#434).
- The node-acceptance sample mounts the DCGM it cannot run without (#393).
- e2e: dump a failing namespace before the teardown reaps it (#388).

### Fixed

- A run that cannot resolve its profile now says so, instead of wedging with an
  empty status (#397).
- A `valueFrom` this dispatcher cannot answer is unset, not silently emptied
  (#416).
- An accelerator is a thing that can compute, not a thing with the right class
  code (#389).
- Both Pair kill paths are reachable after all, and the note that said
  otherwise was wrong (#395).
- gemm-sweep: wire up `gemmThroughputSpreadPct`, dropped from the multi-device
  conversion (#430).
- The non-Go guard in the publish scan could never fire (#390).
- The record-before-kill rule gets a unit-tier assertion, on the path it came
  from (#394); the release-order rule is asserted on two more of the four routes
  (#392).
- A runner that has run on silicon is not merely in tree (#355, #356, #357).

## [0.6.4] - 2026-08-18

### Changed

- The fabric three (ib-write-bw, nccl, gpudirect-rdma) clear their gate, and
  the operator tag stops lying (#382).

### Fixed

- host-health: stop reporting `nicCount=0` for NICs it never looked at (#377).

## [0.6.3] - 2026-08-17

There is no v0.6.2 tag or release. The operator was pinned at v0.6.2 so a
patched image could be published (#348); v0.6.3 is the next tag.

### Added

- AMD runner images, gfx1151: clockprobe-rocm (#310), compute-smoke-rocm (#328),
  memory-bw-rocm (#333), nccl-rocm (#336), and the soak pair thermal-soak-rocm
  and gpu-burn-rocm (#338).
- Plumb DCGM's plugin parameters through the runner, and verify them on GB10
  (#364).
- Two real GB10 DCGM documents, and the shape nobody had written down (#361).
- Both publish workflows scan the image they just pushed (#347).
- The envelope exports the words it tells consumers to switch on (#344).
- Which public packages cost a consumer Kubernetes, as a ledger rather than a
  claim (#341).

### Changed

- Pin the operator at v0.6.2, so the patched image can be published (#348), and
  at v0.6.3, so a git tag can finally name the source (#373).
- Three Go runners move to v0.6.2; all three fabric runners stay back (#363).
- dcgm-diag moves to v0.6.3, nine hours after its last pin (#374).
- The verdict brain stops importing the CRD to get its own vocabulary (#342).
- One stamp, ten runners: the helper divergence ends where it can be guarded
  (#340).
- Two envelope assemblers, one ledger, and the ledger's first catch (#339).
- A sample is a claim about what applying it does to a fleet (#337).
- The kmsg remedy names which dispatcher it applies to, because they differ
  (#362).
- Dependency bumps: docker/login-action 3 to 4 (#359), docker/setup-qemu-action
  3 to 4 (#358).

### Fixed

- A DCGM warning passed the node, and nothing anywhere said so (#329).
- A document we cannot parse is not a part DCGM refused to test (#327).
- A counter whose baseline vanished was not measured, and must not report zero
  (#326).
- A cell the runner could never be told about must not report as a cell (#343).
- A read that moved nothing measured nothing, and must not condemn the disk
  (#334).
- A test aborted before it measured anything is not a node setting (#321).
- A vendor variant directory implements a kind; it is not a kind (#325).
- An Xid code is not an Xid count, and subtracting two of them is not either
  (#324).
- One visible interface is not a declaration that this is a one-NIC node (#332).
- Keep the kubelet's account when the runner was killed after speaking (#368).
- The capture test selects the finding it means, and the parse is ordered
  (#365).
- Delete the `.github` that lived inside `.github`, and guard the shape (#369).

### Security

- Ten runner images build on a Go branch the advisories were never fixed on
  (#335).

## [0.6.1] - 2026-08-14

### Changed

- gemm-sweep: five precisions measured on GB10, and five metrics nothing could
  gate (#303).

### Fixed

- A node DCGM declined to test is not a node that passed (#306).
- A node setting is not a hardware verdict (#305).

### Security

- Six standard-library CVEs were failing every build (#308). v0.6.1 is cut from
  a toolchain that carries the fix. The signed CLI binaries of v0.6.0 were built
  on go1.26.5, which carries six later-disclosed `net/url` advisories
  (GO-2026-5026, GO-2026-5972, GO-2026-6089, GO-2026-6090, GO-2026-6091,
  GO-2026-6218), reachable from `burnin run --sink-url` and the HTML report
  renderer. Use v0.6.1 or later (#309).

## [0.6.0] - 2026-08-11

Do not use this tag's CLI binaries; see the Security entry in v0.6.1.

### Added

- The widened envelope: `baseline`, `violations`, `notEvaluated`,
  `unmeasurable`, `artifacts`, `variantAxes`, `segments`, `cancelReason`,
  `cluster` and an exhaustive `Summary` are now in a tag. They were on `main`
  but in no release (#261). `version` is still `burnin.glimmer.ai/v1alpha1`;
  every change is additive.
- Nine of eleven published runners now have a measurement behind them, taken on
  a two-node DGX Spark cluster (GB10, CC 12.1, driver 580.82.09): compute-smoke,
  host-health, thermal-soak, clockprobe, gpu-burn, memory-bw, memory-stress and
  ib-write-bw, per the release notes.

### Changed

- `Summary` counts all four terminal outcomes (passed, failed, skipped,
  errored). Read the counters or walk `results`, never both: doing both
  double-counts every execution that did not pass. In-flight executions on a
  checkpoint are counted in none of the four (#294).

### Fixed

Four defects found by a pre-tag review, all fixed in #293:

- A variant overlaying `env` or `args` panicked the reconciler.
- The segmented-soak sample failed every healthy node (it gated `xidEvents` on
  thermal-soak, which never emits it).
- A checkpoint published over a soak's fold, delivering a lower peak and a
  shorter window than the run had completed.
- `baseline` was read from the live spec at delivery time, so clearing the flag
  on a running sweep changed every later envelope.

### Known issues

- A thermal-soak pod is SIGKILLed after 60 to 106 seconds in Kubernetes on the
  measured GB10 fleet, while the same image completes its window under the
  bare-metal CLI (#280).
- dcgm-diag (ships no DCGM), nccl and gpudirect-rdma were not verified on
  hardware.
- disk-io, tcp-baseline, fabric-soak, gemm-sweep and fingerprint-probe have
  runner source but no published image, and stay in `WithoutDefault()`.

## [0.5.0] - 2026-08-08

Not verified on real hardware: the GPU fleet was unavailable. The release notes
name v0.3.0 as the last release with measurements behind it.

### Added

- Group scope works with a shipped image: `nccl_pair.cu` is generalised from two
  ranks to N, and the operator dispatches the default nccl image for a Group
  test instead of requiring an explicit `spec.runner.image`.

### Changed

- Ranks that disagree about a metric are now reported as contested; the merge
  still keeps rank 0's value (#121 remains open).
- The kubelet's own explanation (`Terminated.Message`) reaches the stored
  result.

### Fixed

Twenty defects in Group scope found by review, including:

- A worker rank discarded its own miscompare count, so a collective returning
  corrupt data was certified Pass.
- A rank's `n/a` declaration was erased by another rank's number.
- A Skip was concluded from a subset of ranks.
- `serveUniqueId` counted accepts, not ranks.
- A message clamp deleted the note it shipped alongside, and one em dash cost 11
  of 12 ranks their place in the stored result.
- clockprobe's README promised a wedge signal (`powerLimitRatioPct`) that GB10
  cannot produce.
- The README claimed hardware qualification the pins deny, and denied the Group
  runner this release ships.

## [0.4.0] - 2026-08-05

Two changes can produce failures a fleet did not report before. Both correct
false negatives. Not verified on real hardware: only five of the eleven runner
images were rebuilt (compute-smoke, gpudirect-rdma, host-health, ib-write-bw,
nccl). The release notes recommend v0.3.0 for anyone who needs measured images.

### Added

- Group scope executes: one rank per target node, rendezvous through a single
  headless Service, one `TestResult` naming every node. The runner contract is
  `BURNIN_RANK`, `BURNIN_NRANKS`, `BURNIN_ROOT_HOST`, `BURNIN_ROOT_NODE`, with
  no `BURNIN_ROLE`. `maxConcurrentNodes` must be at least the target count.
- compute-smoke separates three questions: can the hardware do NVFP4, does the
  image's kernel implement its MMA path, and does the image carry a cubin.
- Five label-valued metrics registered as Evidence: `xidSource`, `nodeReady`,
  `hostHealthVersion`, `hostHealthStage`, `hostHealthPanic`.
- host-health streams stage breadcrumbs, and a panic is recovered into exit 3
  with the evidence gathered so far.

### Changed

- host-health no longer emits `xidEvents` or `kernelHwErrors` when the scan
  that would have measured them failed. A node whose kernel log could not be
  read now fails a gate on `xidEvents` where it previously passed. Check
  `xidSource` and `xidLogDropped`. `emissionVersion` moves to 2.
- compute-smoke reports a B200, GB200, B300 or GB300 as Error (exit 3) rather
  than Skip. This supersedes the v0.3.0 note that it skips a B200 cleanly.
- Every rank's deadline covers the rendezvous, by `schedulingGracePeriod`.
- `runners/pins_test.go` now asserts driver injection where it is needed.

### Fixed

- A Pair-shaped runner was certifying a Group it cannot run: the three fabric
  runners now exit 3 before any hardware inspection, and the operator refuses
  at plan time.
- host-health: a failed opening scan charged the node's entire Xid history to
  the burn-in window; the kernel-log scan no longer reads all of
  `/var/log/syslog` into memory (44 MB retained became 3.6 MB for a 31.8 MB
  log).
- A Group Skip needs a full turnout, as Pass does.
- A uniformly-failing group still says why.
- Two multi-megabyte binaries untracked from the repository root, with a guard.

## [0.3.0] - 2026-08-04

### Added

- Every image (the operator and all eleven runners) is published for
  linux/amd64 and linux/arm64. `compute-smoke:v0.1.0` and the v0.2.x tags stay
  arm64 only.
- `test/envtest`: a real apiserver and etcd on every PR, driving whole Node and
  Pair-scope runs through the shipped ServiceAccount.
- `test/e2e` on kind, applying `config/crd|rbac|manager` before the image is
  built. Chaos tests on main: kill the manager mid-run, roll the Deployment,
  delete a run mid-flight.
- The threshold linter has a surface: `Malformed` refuses the run before any
  cordon, `Unsound` is recorded as a condition and never blocks, and CRD
  `Pattern` markers reject malformed spellings at admission.
- Runs are admitted once, before the plan is pinned. Overlap is refused as a
  terminal Error naming the holding run; `spec.force` is the escape and records
  that it was used.
- A cordon whose run was deleted is now reaped, from the node side.

### Changed

- A skip must be declared, not merely exited: exit 2 counts as Skip only with
  an upper-case `_SKIP` marker at the start of a line.
- The apiserver now rejects updates to objects carrying a malformed threshold,
  not only new ones.
- Every violated gate is now reported, classified by cause.
- The verdict is written before the hardware is stopped.
- The reads that decide are off the cache.
- Runner images build natively per platform (nccl from 2h38m to about 30m);
  publish-runner pushes by digest and creates the tag only in a merge step.
- memory-bw's thresholds are pinned at about 90% of fleet median, replacing
  gates of 20 GB/s against measured values of about 59, 59 and 121.
- clockprobe, thermal-soak and gpu-burn now carry `sm_80`, `sm_90`, `sm_100`,
  `sm_120` and `sm_121` gencode plus PTX. Before this, a B200 or GB300 had no
  code in the image.
- The README no longer claims five runners ship no image, and its kind table
  carries provenance and licence.

### Fixed

- A crashed runner (an unrecovered Go panic exits 2) was reported as a Skip.
- An empty harvest is Error, not a hardware Fail.
- Runs contending for the same nodes left a node cordoned with no ownership
  stamp.
- CI: a `go.mod` bump to 1.26 left the Dockerfile on `golang:1.24`; nothing
  published the operator image; pushes to main cancelled each other.

### Known issues

- The v0.3.0 images were not re-qualified on GPU hardware beyond host-health on
  a GB10.
- Group scope is still not implemented.

## [0.2.2] - 2026-08-04

The first tag from which the operator can be deployed.

### Fixed

- `.gitignore`'s bare `manager` pattern matched `config/manager/`, so
  `config/manager/manager.yaml` (Deployment, ServiceAccount,
  ClusterRoleBinding, leader-election Role, metrics Service) had never been
  committed. The pattern is now `/manager` and the manifest is added,
  referencing `ghcr.io/baldwinspc/glimmer-burnin:v0.2.0` (#64).

Images are unchanged from v0.2.0.

## [0.2.1] - 2026-08-04

Superseded by v0.2.2. The intended fix did not land.

### Fixed

- `runners/host-health/README.md`: a stale `v0.1.0` tag corrected to `v0.2.0`.
  This is the entire diff. The release was cut to fix the operator image
  reference inside `config/manager/manager.yaml`, which git was not tracking.

## [0.2.0] - 2026-08-03

The declared suite, qualified on real hardware (two DGX Sparks, Kubernetes
v1.32.0, both nodes GB10, ConnectX-7 over 200G RoCE, per the release notes).

### Added

- Pair-scope execution: two pinned pods, headless-Service rendezvous,
  Ready-gated client, `BURNIN_ROLE`, `BURNIN_PEER_HOST`, `BURNIN_PEER_NODE`, one
  verdict naming both nodes, precedence Error > Fail > Skip > Pass.
- Ten new runner images: clockprobe, host-health, memory-bw, memory-stress,
  dcgm-diag, thermal-soak, gpu-burn, ib-write-bw, nccl, gpudirect-rdma.
- The clockprobe sustained-clock-under-load gate.
- The `BurnInSchedule` CRD: cron recurrence with history limits and a
  concurrency guard.
- The `NodeFingerprint` reconciler: populates the CRD, computes a stable digest,
  emits a `Drifted` condition.
- Prometheus exposition: `SinkPrometheus` is no longer a permanent error.
- Checkpoint deliveries: a long soak reports mid-run.
- `maxConcurrentNodes`, default 1, with per-wave cordoning.
- `repeatCount` and `retryOnErrorLimit`: retries re-run Error verdicts only.
- Cancellation and a run-level deadline, making `RunCancelled` reachable.
- `RunnerSpec.hostPaths`: assert-only hostPath kinds.
- `Threshold.Applicability` (`Required` or `RequiredIfMeasurable`) and an
  explicit `n/a` runner sentinel.

### Changed

- compute-smoke exit codes corrected: infrastructure faults ("no usable CUDA
  device", a binary not compiled for SM120/SM121, CUDA runtime and CUTLASS setup
  errors) are now exit 3 (Error) instead of exit 1 (Fail). `v0.1.0` is
  unchanged for anyone pinning it.
- Five documented thresholds corrected by measurement: `bandwidthGbps` 180 to
  89, `busBandwidthGBs` 20 to 10.8, clockprobe `sustainedClockPct` 90 to 70,
  thermal-soak `sustainedClockPct` 90 to 60, and `eccErrors == 0` made
  applicability-gated.

### Fixed

- Cordon deadlock: the controller cordoned the node it was about to test, then
  created a runner pod that did not tolerate the cordon.
- Stranded cordons: prior schedulability is now captured once per run.
- `NotEqual` always passed against a non-finite value.
- The GB10 vendor branch is gone from the reconciler.

### Known issues

- linux/arm64 only.
- Group scope is not implemented and settles as an Error.
- Fabric tests need a node-level `RLIMIT_MEMLOCK` raise.
- dcgm-diag ships no DCGM; the site supplies it at runtime.
- The thermal-soak power-delivery wedge behaviour is inferred from source, not
  observed (#61).
- v0.2.0 ships no operator deployment manifest; see v0.2.2.

[Unreleased]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.12.2...HEAD
[0.12.2]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.12.1...v0.12.2
[0.12.1]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.12.0...v0.12.1
[0.12.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.11.3...v0.12.0
[0.11.3]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.11.2...v0.11.3
[0.11.2]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.11.1...v0.11.2
[0.11.1]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.10.4...v0.11.0
[0.10.6]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.10.5...v0.10.6
[0.10.5]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.10.4...v0.10.5
[0.10.4]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.10.3...v0.10.4
[0.10.3]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.10.2...v0.10.3
[0.10.2]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.10.1...v0.10.2
[0.10.1]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.6.4...v0.7.0
[0.6.4]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.6.3...v0.6.4
[0.6.3]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.6.1...v0.6.3
[0.6.1]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.2.2...v0.3.0
[0.2.2]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/baldwinSPC/glimmer-burnin/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/baldwinSPC/glimmer-burnin/releases/tag/v0.2.0
