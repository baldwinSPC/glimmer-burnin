# Decision record: implementation language for new host-level components

**Status:** Proposed — accepted when this PR merges.
**Issue:** #698. **Evidence:** #697 (PR #900), #696 and #734 (PR #901).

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

**All figures below were measured on macOS arm64 (Apple M5 Pro).** None are Linux
numbers. No spike built a CUDA or HIP kernel, touched a GPU or booted an initramfs.

### Operator on kube-rs (#697, PR #900)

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

### Runner host harness in Rust (#696, PR #901)

`gpu-burn`'s device fold, kmsg watch, NVML loader, a reduced soak engine and the
verdict were ported. The kernel stays behind a 7-function C ABI. Only a CPU stub
of that ABI was linked and tested. `gb_kernel_cuda.cu` was written but **not compiled** (no nvcc).

Checks: a differential test compiles the real `device_fold.h` and
`kmsg_watch.h` and diffs stdout and stderr byte for byte (9 boards, 21 limit
strings × 2 vendors, 19 kmsg records, every chunk size 1–64, 24 numbers); 13
runner-contract cases; the operator's real `pkg/runner.Parse` reads the output
correctly. All identical or passing.

| | C++ today | Rust spike |
|---|---|---|
| fold, lines | 347 | 344 |
| kmsg, lines | 230 | 214 |
| NVML loader, lines | 147 | 170 |
| engine | ~1180 (full) | 810 (reduced scope) |
| third-party dependencies | 0 | 0 |
| stripped binary | not measured here | 452 KiB, libSystem only (macOS) |

Findings: the port is mechanical and output can be byte-identical; line counts
do not fall; the duplication that motivates the port comes from per-runner
Docker build contexts, which a Rust workspace has too, and the same fix
(repo-root context or vendoring) works for shared C++; `Drop` makes the
double-release class unwritable but does nothing for vacuous gates; every NVML
call stays `unsafe`. Costs: a second toolchain in every soak image, `build.rs`
glue for `cudart_static`, a crate licence gate and Rust review capacity.

### Node sampler in Go and Rust (#734, PR #901)

The same sampler (NVML via `dlopen`, amdgpu sysfs, `/dev/kmsg` follow, a unix
socket) was written twice with byte-identical output, both passing the same
fixture test.

| | Go | Rust |
|---|---|---|
| Stripped binary | 2576 KiB | 436 KiB |
| RSS, one sample | 9.1 MiB | 2.1 MiB |
| RSS, 20k samples | 16.2 MiB | 2.8 MiB |
| RSS while serving, 10 ms interval | 13.7–15.0 MiB | 2.5 MiB |
| Startup + 1 sample + exit | 6.2–6.4 ms | 3.0 ms |
| CPU per sample | 190–203 µs | 164–165 µs |
| Lines (non-comment) | 339 | 418 |
| Dynamic libraries | libSystem, CoreFoundation, libresolv | libSystem |

NVML must be loaded with `dlopen`. Go reaches `dlopen` only through cgo, so a Go
agent cannot be built with `CGO_ENABLED=0`. Reasoned, not run: `libnvidia-ml.so.1`
is a glibc shared object, so either language needs a dynamic glibc process (and
the glibc loader in the initramfs) to use NVML. Without NVML both could be fully
static; Rust needs the `*-linux-musl` target, Go needs nothing.

### Licences (from #697)

`check-licenses.py` in the kube-rs spike resolved 229 crates against
`hack/licenses-allowed.txt`. Three are not on the list: `foldhash` (Zlib,
linked into the Linux binary), `unicode-ident` (`Unicode-3.0` part of the
expression, build time only) and `webpki-root-certs` (CDLA-Permissive-2.0, not
on Linux targets). #696 also found that `Unicode-3.0` arrives with the first
derive macro. All are permissive, but each is a licensing decision, and the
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
   supports is a sampler in an initramfs: about 5× smaller on disk and 4–6×
   smaller resident than Go on the machine measured. Where footprint is not a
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

- Any Linux amd64 or arm64 figure: binary size, RSS, startup, build time. Go's
  runtime and glibc's allocator behave differently there.
- Image size, and an actual initramfs boot.
- Real NVML and real `/dev/kmsg`; both were covered by stand-ins.
- Compiling and linking `gb_kernel_cuda.cu` with nvcc, the `ldd` licence guard
  on a Rust binary, full-run output against the C++ binary on a GPU, and the ROCm
  sibling behind the same ABI.
- Leader election, metrics and multi-replica behaviour on kube-rs; the cordon reaper.
- kind: the kube-rs spike used envtest because Docker was unavailable.
