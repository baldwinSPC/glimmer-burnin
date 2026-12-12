# Decision record: implementation language for new host-level components

**Status:** Proposed — accepted when this PR merges.
**Issue:** #698. **Evidence:** #697 (spike #900), #696 and #734 (spike #901).

Where this lives: design records and spike write-ups for this project sit in
`docs/dev/` next to `multi-device.md` and `spike-intel-xpu-manager.md`. #694
may move design proposals elsewhere; if it does, this file moves with them.

## Context

The operator, the CLI and the runner harnesses are written in Go and C++/CUDA/HIP.
Three things that do not exist yet need a language: a node agent, an
out-of-band collector and a PXE live-image runner. For those, language is a free
choice. Two existing questions are tied to it: whether the operator should be
rewritten in Rust, and whether the C++ runner host harness (telemetry sampling,
kmsg watch, device fold, report emission) should move to a shared Rust crate.

The F9 milestone ran three time-boxed spikes to decide this on measurements. Each
is a spike, not product code. None is built into an image or run by required CI.

## Options

1. **Keep Go for everything new.** One language, one toolchain, one review pool,
   one licence check.
2. **Rewrite the operator in Rust (kube-rs).**
3. **Port the runner host harness to Rust**, keeping the CUDA/HIP kernels behind a C ABI.
4. **Allow Rust for new, small host-level components** where binary size,
   resident memory or static linking matters, and keep Go and C++ everywhere else.

## Evidence

**The figures below were measured on macOS arm64 (Apple M5 Pro).** Linux
figures are limited to two:
- the published C++ gpu-burn image, read from the registry
- a cross-compiled Rust sampler's size

No spike built a CUDA or HIP kernel, touched a GPU or booted an initramfs.

The #696 and #734 numbers are final. They come from each spike's `bench.sh`,
and the two runs cited are committed beside it as `results-macos-arm64-run*.txt`
(`spikes/rust/gpu-burn-harness/`, `spikes/sampler/`). A range is run 1–run 2.
The machine was shared with other builds while they ran, so sizes, RSS and code
counts are exact, and timings carry noise.

### Operator on kube-rs (#697, spike #900)

The NodeFingerprint reconciler was ported to kube-rs 5.3 and run against a real
kube-apiserver and etcd (the envtest binaries) with the shipped CRD. Digests,
names and memory parsing matched golden values printed by the Go code byte for
byte. 8 envtest cases pass. The orphaned-cordon reaper was not ported.

| | Go | Rust |
|---|---|---|
| Controller + types, lines | 803 | 1,025 (incl. 91 of Quantity parsing Go gets from apimachinery) |
| Tests, lines | 658 (fake-client unit tests) | 270 unit + 566 envtest (122 of it a hand-built control-plane harness) |
| Cold release build | 12.5 s wall, 78 s CPU, whole operator | 24.5 s wall, 182 s CPU, one controller (171 crates on Linux) |
| Incremental release, one-line edit | 0.45 s | 4.1–4.6 s |
| Stripped binary | 31.8 MB, all controllers | 8.85 MB, one controller (scopes differ; not comparable) |

Can kube-rs carry the test strategy?

| Mechanism | kube-rs | Verdict |
|---|---|---|
| Real apiserver | no `envtest` equivalent; hand-rolled harness | works, costs a harness |
| Conflict injection | `tower::Layer` (about 60 lines vs about 15) | works, more ceremony |
| Fake clock | injected closure | trivial |
| Uncached reads | `Api::get` is uncached by default | works; default is the safer one |
| Fake client (unit tier) | none; only `tower-test` mocks | gap |

Gaps a full port would hit: leader election (third-party crate), predicates on
the primary resource (behind kube's `unstable-runtime` feature), per-key backoff
(hand-written), metrics, probes and webhooks (hand-built), Events written to
`events.k8s.io/v1` instead of core/v1 (RBAC changes), no controller-gen
counterpart for CRDs and RBAC, and about 120 lines of apimachinery helpers
hand-ported. The port found no correctness advantage for this controller beyond
a UTF-8 slicing bug in the Go message clamp (cosmetic) and the uncached-by-default client.

### Runner host harness in Rust (#696, spike #901)

`gpu-burn`'s device fold, kmsg watch, NVML loader, a reduced soak engine and the
verdict were ported. The kernel stays behind a 7-function C ABI. Only a CPU stub
of that ABI was linked and tested. `gb_kernel_cuda.cu` was written but **not compiled** (no nvcc).

Checks:
- A differential test compiles the C++ `device_fold.h` and `kmsg_watch.h`, as
  of the commit the port was written against (pinned in the spike), and diffs
  stdout and stderr byte for byte. The fixtures are 9 boards, 21 limit strings
  × 2 vendors, 19 kmsg records, every chunk size from 1 to 64, and 24 numbers.
- 13 runner-contract cases.
- The operator's real `pkg/runner.Parse` reads the output correctly.

All are identical or passing.

| | C++ runner | Rust spike |
|---|---|---|
| fold, lines | 347 at the pin, 380 now | 379 |
| kmsg, lines | 230 at the pin, 320 now | 215 |
| NVML loader, lines | 147 at the pin, 163 now | 176 |
| engine + main, lines | 1223 at the pin, 1517 now (incl. kernels) | 904 (reduced scope) + 124 FFI glue |
| clean release build, host side | needs nvcc | 0.8–1.1 s (incremental 0.5 s) |
| binary | 1459 KiB amd64, published v0.7.2, unstripped, incl. 142 KiB fatbin | 451 KiB stripped, CPU stub, macOS |
| image, compressed | 10.6 MiB amd64 / 10.9 MiB arm64 (10.1–10.4 MiB is the `distroless/cc` base) | not built; same base and fatbin, so within a few hundred KiB |
| startup to first verdict / RSS in a 15 s burn | needs nvcc and a GPU | 4.1–4.7 ms / 2.2–2.3 MiB (CPU stub) |
| host-loop CPU | needs a GPU | 0.27–0.40 % of one core (upper bound) |
| unsafe surface | all of it | 32 `unsafe` blocks, 2 `unsafe fn`, 11 `extern "C"` declarations |
| third-party dependencies | 0 | 0 |

Two more measurements bear on the decision:
- **Drift.** Since the commit the port was written against, the C++ it ports grew by about 22 %.
  Main added fatal kernel-signature classification, which the Rust port lacks.
  Catching up would need the `regex` crate, its first real crate graph.
- **The ROCm sibling.** It sizes at 118 lines of kernel shim plus 598 lines of
  ROCm-only host code to port (`amd_health.h`, `hwmon_*`, `gfx_offload.h`).

Findings: the port is mechanical and output can be byte-identical; line counts
do not fall; the duplication that motivates the port comes from per-runner
Docker build contexts, which a Rust workspace has too, and the same fix
(repo-root context or vendoring) works for shared C++; `Drop` makes the
double-release class unwritable but does nothing for vacuous gates; every NVML
call stays `unsafe`. Costs: a second toolchain in every soak image, `build.rs`
glue for `cudart_static`, a crate licence gate and Rust review capacity.

### Node sampler in Go and Rust (#734, spike #901)

The same sampler (NVML via `dlopen`, amdgpu sysfs, `/dev/kmsg` follow, a unix
socket) was written twice with byte-identical output, both passing the same
fixture test.

| | Go | Rust |
|---|---|---|
| Stripped binary | 2576 KiB (1065 KiB gzipped) | 436 KiB (195 KiB gzipped); 540 KiB static musl on Linux x86_64 |
| Image, compressed (`distroless/cc` base + binary layer) | ≈ 11.2–11.5 MiB | ≈ 10.4–10.7 MiB |
| RSS, one sample | 9.1 MiB | 2.1 MiB |
| RSS, 20k samples | 16.0–17.7 MiB | 2.7–2.8 MiB |
| RSS while serving, 10 ms interval | 13.8–14.0 MiB | 2.5 MiB |
| Startup + 1 sample + exit | 7.2–12.0 ms | 4.9–5.1 ms |
| CPU per sample | 214–384 µs | 178–212 µs |
| Sampling-loop CPU while serving at 1 s / 100 ms / 10 ms | 0.12 / 0.63 / 4.5–5.9 % of a core | 0.07–0.10 / 0.41–0.47 / 3.4 % |
| Clean build / incremental | 3.9–4.0 s (std compiled) / 0.10–0.14 s | 0.7–1.3 s (std prebuilt) / 0.5–0.9 s |
| Lines (non-comment) | 338 | 417 |
| FFI surface | 14 cgo call sites, 8 `unsafe.Pointer`, 16 lines of C shims | 3 libc declarations, 6 `unsafe` blocks, 1 `unsafe fn` |
| Dynamic libraries | libSystem, CoreFoundation, libresolv | libSystem |

The image gap is about 7 %, not 5×: the glibc base both need dominates.
Measuring the FFI surface turned up a real bug in the Go half. It held NVML's
opaque device handles in `unsafe.Pointer`, and about half of the 20 000-sample
runs died with `invalid pointer found on stack` on the fake NVML's
small-integer handles. Real NVML returns heap addresses, so it would probably
not trip on hardware, but it is undefined behaviour under cgo's rules. The
handle now crosses as `uintptr_t`. Rust has no runtime that inspects the
handle, so this class of bug cannot happen there.

NVML must be loaded with `dlopen`. Go reaches `dlopen` only through cgo, so a Go
agent cannot be built with `CGO_ENABLED=0`. Reasoned, not run: `libnvidia-ml.so.1`
is a glibc shared object, so either language needs a dynamic glibc process (and
the glibc loader in the initramfs) to use NVML. Without NVML both could be fully
static; Rust needs the `*-linux-musl` target, Go needs nothing.

### Licences

`check-licenses.py` in the kube-rs spike resolved 229 crates against
`hack/licenses-allowed.txt`. Three are not on the list: `foldhash` (Zlib,
linked into the Linux binary), `unicode-ident` (`Unicode-3.0` part of the
expression, build time only) and `webpki-root-certs` (CDLA-Permissive-2.0, not
on Linux targets). #696 also found that `Unicode-3.0` arrives with the first
derive macro. The #696 and #734 spikes avoid both by design. Their whole graphs
are the spike crates themselves (Apache-2.0), and the Go sampler requires only
the standard library. Neither licence is shipped by any image or by the root
Go module. All are permissive, but each is a licensing decision, and the
root licence check covers only the Go module graph.

## Decision (recommendation)

1. **The operator stays in Go. No-go on a rewrite.** kube-rs can carry the test
   strategy, but the port costs its own envtest harness, the fake-client tier,
   third-party leader election and metrics, an unstable feature flag,
   hand-maintained CRD and RBAC, a licence change and about 1.3× the code for
   one controller, with no correctness gain found.
2. **Runner harnesses stay as they are (C++ host, CUDA/HIP kernels).** No-go on
   a port: parity in size and behaviour, a narrow safety gain, a standing
   toolchain and review cost. The duplication is addressed by build-context
   layout, in C++.
3. **Rust is permitted for new, small host-level components, only where size,
   resident memory or static linking matters.** The example the evidence
   supports is a sampler in an initramfs. On the machine measured, it is about
   6× smaller on disk and 4–6× smaller resident than Go, and it needs no cgo
   boundary. In a container image the saving is only about 7 %, so image size
   alone is not a reason. Where footprint is not a
   hard requirement, the default is Go.
4. **Gate: no Rust ships until** `Zlib` and `Unicode-3.0` are added to
   `hack/licenses-allowed.txt`, each with its reason, and a cargo licence check
   (the spike's `check-licenses.py` is a starting point) runs in CI against that
   file. This record does not edit the allow-list; that is a separate change
   with its own review.

Revisit if the C++ harness produces another ownership-class bug after the
build-context de-duplication lands, or if the Linux numbers below change the
size and memory picture.

## Consequences

- One language for the operator, CLI and runner harnesses; contributors need not
  read Rust to review a verdict change.
- A Rust component brings a second toolchain into whichever image builds it, a
  second lockfile to audit (govulncheck does not cover crates) and Rust review capacity.
- The spike code under `spikes/` is reference material, not a supported shared
  crate. The kmsg, fold and NVML modules are a starting point if a Rust
  component is approved.
- The Go sampler remains a viable fallback, with the cgo and CGO_ENABLED=0 cost
  stated above.

## Not measured

- Linux RSS, startup, CPU and build time for any spike. Go's runtime and glibc's
  allocator behave differently there. Measured on Linux so far: the Rust
  sampler's size, by cross-compiling, and the published C++ image's sizes.
- A built image for either sampler or for the Rust harness; the sizes above
  are base + layer arithmetic. An actual initramfs boot.
- Real NVML and real `/dev/kmsg`; both were covered by stand-ins.
- Compiling and linking `gb_kernel_cuda.cu` with nvcc, the `ldd` licence guard
  on a Rust binary, full-run output against the C++ binary on a GPU, and the ROCm
  sibling behind the same ABI (sized above, not built).
- Leader election, metrics and multi-replica behaviour on kube-rs; the cordon reaper.
- kind: the kube-rs spike used envtest because Docker was unavailable.
