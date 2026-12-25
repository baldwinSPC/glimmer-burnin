# Compatibility

Which operator release goes with which Kubernetes versions, which CRD version,
and which runner images. Every cell is read from a file in the release's tag
(`.github/workflows/ci.yml`, `config/crd/`, `pkg/runnerimages/images.go`) or from
that release's published notes. Where the repository does not record a fact, the
cell says so instead of guessing.

[CHANGELOG.md](../CHANGELOG.md) says what changed; [upgrading.md](upgrading.md)
says how to move between rows of the tables below.

## Operator, Kubernetes and CRD

"Tested in CI" means what `ci.yml` at that tag ran. CI does not test a range: it
runs one envtest control plane and one kind cluster, so a version not named here
is untested, not unsupported.

| operator | CRD API version | envtest control plane (every PR) | kind (e2e) |
|---|---|---|---|
| v0.2.0, v0.2.1, v0.2.2 | `burnin.glimmer.ai/v1alpha1` | none | none |
| v0.3.0 to v0.10.6 | `burnin.glimmer.ai/v1alpha1` | Kubernetes 1.36.2 (`setup-envtest@release-0.24 use 1.36.2`) | kind v0.30.0; the node image was kind's own default until it was pinned (see below) |
| v0.11.0, v0.11.1, v0.11.2, v0.11.3, v0.12.0, v0.12.1, v0.12.2 | `burnin.glimmer.ai/v1alpha1` (storage) and `burnin.glimmer.ai/v1beta1` | Kubernetes 1.37.0 (`setup-envtest@release-0.25 use 1.37.0`) | kind v0.33.0 with node image `kindest/node:v1.37.0` (digest in `ci.yml`) |

v0.10.5 and v0.10.6 were cut on the `release/v0.10` branch from v0.10.4, for
the `burnin` CLI only. Their `ci.yml` is v0.10.4's, and no operator image was
published for either tag, so the newest operator before v0.11.0 is v0.10.4.

v0.11.2 was cut on the `claude/release-v0.11.2` branch from v0.11.1, with #1262
only, and v0.11.3 on the `claude/release-v0.11.3-patch` branch from v0.11.2,
with #1264 only. Their `ci.yml` is v0.11.1's.

From the first release cut after this was added, CI pins the e2e node image
(digest in `ci.yml`); v0.11.0 pins
kind node image `kindest/node:v1.37.0` under kind v0.33.0. Earlier tags pinned
kind node image `kindest/node:v1.34.0`. That v1.34.0 image is what
kind v0.30.0 ships by default, so no earlier release's e2e ran on anything
else; the earlier rows are not pinned in their own `ci.yml`, so that is
inferred from kind's release notes rather than recorded in the tag. A test
fails if `ci.yml` and this paragraph disagree.

The operator is built against `k8s.io/*` v0.37.x and `controller-runtime`
v0.25.x from v0.11.0 (`go.mod` at v0.11.0), and against `k8s.io/*` v0.36.x and
`controller-runtime` v0.24.x before it (`go.mod` at v0.10.4 to v0.10.6).

Verification on real clusters is separate from CI and is recorded only in
release notes. v0.2.0's notes record a two-node DGX Spark cluster running
Kubernetes v1.32.0. No later release note records a different Kubernetes
version.

### CRD versions

All six CRDs (`BurnInRun`, `BurnInTest`, `BurnInProfile`, `BurnInSchedule`,
`BurnInSink`, `NodeFingerprint`) serve a single version, `v1alpha1`, in every
release from v0.2.0 to v0.10.6. There has been no API version bump, so there is
no conversion to run. Within `v1alpha1`, fields are added between releases:
the CRDs of a newer release accept objects an older release's CRDs reject
(for example `RunnerSpec.supplementalGroups`, added in v0.10.0). Upgrade the
CRDs before, or with, the operator. See [upgrading.md](upgrading.md).
v0.11.0 adds four CRDs and serves `v1beta1` beside `v1alpha1`, which stays the
storage version; see [api-versioning.md](api-versioning.md).

## Operator and default runner images

`pkg/runnerimages/images.go` is the one table that says which image implements
which TestKind. The images are published as
`ghcr.io/baldwinspc/glimmer-burnin-<kind>:<tag>`; a tag is immutable. The
operator image is `ghcr.io/baldwinspc/glimmer-burnin:<version>`.

Before v0.6.0 the table did not exist in the tree, and the release notes name
no per-kind tags; read the notes of the release you run. v0.2.1 and v0.2.2 did
not rebuild images: they carry the v0.2.0 tags.

A cell of `-` means the kind had no default image in that release. v0.6.2 was
never tagged.

| kind | v0.6.0, v0.6.1 | v0.6.3 | v0.6.4 | v0.7.0 | v0.8.0 | v0.9.0 | v0.10.0 to v0.12.2 |
|---|---|---|---|---|---|---|---|
| compute-smoke | v0.6.0 | v0.6.0 | v0.6.0 | v0.6.0 | v0.7.0 | v0.7.0 | v0.7.0 |
| clockprobe | v0.6.0 | v0.6.0 | v0.6.0 | v0.6.0 | v0.7.0 | v0.7.0 | v0.7.1 |
| dcgm-diag | v0.6.0 | v0.6.3 | v0.6.3 | v0.6.3 | v0.7.2 | v0.7.2 | v0.7.3 |
| host-health | v0.6.0 | v0.6.2 | v0.6.4 | v0.6.4 | v0.7.1 | v0.7.1 | v0.7.2 |
| memory-bw | v0.6.0 | v0.6.0 | v0.6.0 | v0.6.0 | v0.7.1 | v0.7.1 | v0.8.0 |
| memory-stress | v0.6.0 | v0.6.2 | v0.6.2 | v0.6.2 | v0.6.2 | v0.6.2 | v0.6.2 |
| thermal-soak | v0.6.0 | v0.6.0 | v0.6.0 | v0.6.0 | v0.7.1 | v0.7.1 | v0.7.2 |
| gpu-burn | v0.6.0 | v0.6.0 | v0.6.0 | v0.6.0 | v0.7.1 | v0.7.1 | v0.7.2 |
| ib-write-bw | v0.6.0 | v0.6.0 | v0.6.4 | v0.6.4 | v0.6.4 | v0.6.4 | v0.6.5 |
| nccl | v0.6.0 | v0.6.0 | v0.6.4 | v0.6.4 | v0.7.0 | v0.9.0 | v0.9.1 |
| gpudirect-rdma | v0.6.0 | v0.6.0 | v0.6.4 | v0.6.4 | v0.6.4 | v0.6.4 | v0.6.4 |
| gemm-sweep | - | - | - | v0.6.4 | v0.7.0 | v0.7.0 | v0.7.0 |
| tcp-baseline | - | - | - | - | v0.1.1 | v0.1.1 | v0.1.2 |
| disk-io | - | - | - | - | v0.1.2 | v0.1.2 | v0.1.2 |

Kinds with no default image in any release need `spec.runner.image` (see
`runnerimages.WithoutDefault()`). At v0.12.2 those are `custom` plus the 17
built-in kinds without a published default image listed in the
[README](../README.md#test-kinds).

### Current defaults (v0.12.2)

This table is checked against `pkg/runnerimages` by
`hack/changelog`: it fails CI if a default image is missing here or if a tag
here no longer matches the code.

| kind | image | vendor |
|---|---|---|
| clockprobe | `ghcr.io/baldwinspc/glimmer-burnin-clockprobe:v0.7.1` | nvidia |
| compute-smoke | `ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.7.0` | nvidia |
| dcgm-diag | `ghcr.io/baldwinspc/glimmer-burnin-dcgm-diag:v0.7.3` | nvidia |
| disk-io | `ghcr.io/baldwinspc/glimmer-burnin-disk-io:v0.1.2` | any |
| gemm-sweep | `ghcr.io/baldwinspc/glimmer-burnin-gemm-sweep:v0.7.0` | nvidia |
| gpu-burn | `ghcr.io/baldwinspc/glimmer-burnin-gpu-burn:v0.7.2` | nvidia |
| gpudirect-rdma | `ghcr.io/baldwinspc/glimmer-burnin-gpudirect-rdma:v0.6.4` | nvidia |
| host-health | `ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.7.2` | nvidia |
| ib-write-bw | `ghcr.io/baldwinspc/glimmer-burnin-ib-write-bw:v0.6.5` | any |
| memory-bw | `ghcr.io/baldwinspc/glimmer-burnin-memory-bw:v0.8.0` | nvidia |
| memory-stress | `ghcr.io/baldwinspc/glimmer-burnin-memory-stress:v0.6.2` | any |
| nccl | `ghcr.io/baldwinspc/glimmer-burnin-nccl:v0.9.1` | nvidia |
| tcp-baseline | `ghcr.io/baldwinspc/glimmer-burnin-tcp-baseline:v0.1.2` | any |
| thermal-soak | `ghcr.io/baldwinspc/glimmer-burnin-thermal-soak:v0.7.2` | nvidia |

(The table is sorted by kind name, which is how the test reads it.)

Seven of these pins are older than their runner's source in v0.10.0 to v0.10.6
(thermal-soak, gpu-burn, memory-bw, disk-io, clockprobe, host-health,
gemm-sweep); the releases were published with `acknowledge_stale_pins`. See the
v0.10.0 entry in the changelog. v0.11.0 through v0.12.2 were published the same
way with 19 stale pins, every default above and the five `-rocm` defaults; each
release's changelog entry names them and the `-unverified` images a site can opt
into. Each pin is a hardware-verification claim and is bumped one runner at a
time, never in bulk.

### Toolchain versions per runner image

Read from each `runners/*/Dockerfile` at the current tree (v0.12.2 plus
anything merged since). These are what a runner is built against, not what a
node must have: driver, CUDA runtime and DCGM requirements on the node are the
site's. The `dcgm-diag` image ships no DCGM; its DCGM version is the source tag
whose field-id header is checked at build time. Regenerate with
`go test ./hack/changelog -run Toolchain -update`; a test fails on drift.

<!-- BEGIN runner-toolchains: generated by `go test ./hack/changelog -run Toolchain -update`; do not edit by hand -->

| runner | CUDA (base image) | ROCm | NCCL / RCCL | DCGM (headers read at build) | perftest |
|---|---|---|---|---|---|
| clockprobe-rocm | - | 7.14.0 | - | - | - |
| clockprobe | 13.0.1 | - | - | - | - |
| compute-smoke-rocm | - | 7.14.0 | - | - | - |
| compute-smoke-sm10x | 13.0.1 | - | - | - | - |
| compute-smoke | 13.0.1 | - | - | - | - |
| dcgm-diag | - | - | - | 4.2.3 | - |
| fabric-soak | - | - | - | - | 4.4-0.37 |
| gemm-sweep-rocm | - | 7.14.0 | - | - | - |
| gemm-sweep-sm10x | 13.0.1 | - | - | - | - |
| gemm-sweep | 13.0.1 | - | - | - | - |
| gpu-burn-rocm | - | 7.14.0 | - | - | - |
| gpu-burn | 13.0.1 | - | - | - | - |
| gpudirect-rdma | 12.9.1 | - | - | - | 4.4-0.37 |
| gpudirect-storage | 13.0.1 | - | - | - | - |
| hpl-mxp-rocm | - | 7.14.0 | - | - | - |
| hpl-mxp | 13.0.1 | - | - | - | - |
| ib-write-bw | - | - | - | - | 4.4-0.37 |
| memory-bw-rocm | - | 7.14.0 | - | - | - |
| memory-bw | 13.0.1 | - | - | - | - |
| nccl-rocm | - | 7.14.0 | RCCL, as shipped in the ROCm image | - | - |
| nccl | 12.9.1 | - | 2.27.7-1 | - | - |
| p2p-link-soak-rocm | - | 7.14.0 | - | - | - |
| p2p-link-soak | 13.0.1 | - | - | - | - |
| pcie-link-soak-rocm | - | 7.14.0 | - | - | - |
| pcie-link-soak | 13.0.1 | - | - | - | - |
| power-swing-rocm | - | 7.14.0 | - | - | - |
| power-swing | 13.0.1 | - | - | - | - |
| rvs-diag | - | 7.2.4 | - | - | - |
| thermal-soak-rocm | - | 7.14.0 | - | - | - |
| thermal-soak | 13.0.1 | - | - | - | - |
| vram-pattern-rocm | - | 7.14.0 | - | - | - |
| vram-pattern | 13.0.1 | - | - | - | - |

<!-- END runner-toolchains -->

### AMD (`-rocm`) images

The `-rocm` runners are not in the default table above. Through v0.10.6 a
vendor-variant image is selected only through a test's `imagesByVendor` list,
and their tags are not pinned by the operator. From v0.11.0,
`pkg/runnerimages` pins five of them at v0.1.0 (`clockprobe-rocm`,
`compute-smoke-rocm`, `gpu-burn-rocm`, `memory-bw-rocm`, `thermal-soak-rocm`)
as the default on a node fingerprinted as AMD; `imagesByVendor` still wins, and
the other `-rocm` runners (`nccl-rocm` among them) have no pin. They first
targeted gfx1151 (added in v0.6.3) and were rebased on ROCm 7.2.3 in v0.10.0;
the current source builds for the list in `runners/common/rocm_targets`. The
release notes say only that thermal-soak-rocm v0.1.0 was built on 2026-10-04.
See [vendors/amd.md](vendors/amd.md).

## Hardware the images were run on

Only what the repository records. Nothing here is a support statement for other
hardware.

- NVIDIA GB10 (compute capability 12.1), driver 580.82.09, two-node DGX Spark
  cluster: a full pass of the sixteen kinds built into the operator at v0.6.3,
  recorded in the `pkg/runnerimages/images.go` comments. Later pins carry their
  own verification notes there.
- The same fleet verified the v0.6.0 measurements (nine of eleven published
  runners) and the multi-device conversion at v0.7.0.
- DCGM is not shipped in `dcgm-diag`; the site mounts its own. Its driver and
  DCGM versions are the site's.
- ROCm: one gfx1151 machine ran the five pinned `-rocm` runners on ROCm 7.2.3
  (the v0.10.0 rebase, recorded in its commit and referenced from
  `pkg/runnerimages/images.go`). The repository records no AMD fleet
  verification.

For vendor behaviour see [vendors/](vendors/README.md).
